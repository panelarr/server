// SPDX-License-Identifier: GPL-3.0-or-later

package chapters

import (
	"cmp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
)

// Chapters without a number can't be matched across copies by number, and
// each is a chapter of its own, kept under the source chapter it came from.
// So that a copy of one the work already has isn't taken for a new chapter,
// they are also compared by name, and by volume and number when both give
// one.

// movedWithin is how recently a copy must have been listed for a new one to
// take over its chapter. A changed key shows up as the old copy going and the
// new one coming in one check, so the old one was last listed at the check
// before; a week covers scheduled checks and a source failing for some days.
// A later chapter of the same name ("Notice") is another one, and must not
// come up as already read.
const movedWithin = 7 * 24 * time.Hour

// extraName is what an unnumbered chapter is compared by.
type extraName struct {
	name, volume string
	// number is the one the source gives (an extra stands apart from the
	// numbered run even with one), or nil.
	number *float64
}

// extraNameOf reads a chapter's name for comparing: its words, without
// case, punctuation, volume and bracketed scanlator tags. Brackets with a
// digit in them stay: "[Part 2]" tells chapters apart. The name is empty
// when nothing is left, which matches nothing.
func extraNameOf(volume, name string, number *float64) extraName {
	rest := bracketRe.ReplaceAllStringFunc(name, func(b string) string {
		if strings.ContainsFunc(b, unicode.IsNumber) {
			return b
		}
		return " "
	})
	for _, re := range volumeRe {
		rest = re.ReplaceAllString(rest, " ")
	}
	words := strings.FieldsFunc(strings.ToLower(rest), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) })
	return extraName{name: strings.Join(words, " "), volume: VolumeOf(volume, name), number: sourceNumber(number)}
}

// same reports whether two names are of one chapter. Sources often leave
// the volume and number out, so only two that are given and differ tell
// chapters apart.
func (a extraName) same(b extraName) bool {
	return a.name != "" && a.name == b.name &&
		(a.volume == "" || b.volume == "" || a.volume == b.volume) &&
		(a.number == nil || b.number == nil || *a.number == *b.number)
}

// extraCopy is a source's copy of an unnumbered chapter.
type extraCopy struct {
	chapterID, seriesID uuid.UUID
	name                extraName
	// present: the source still lists it.
	present    bool
	lastSeen   time.Time
	uploadedAt *time.Time
}

// movedExtras finds the chapters that newly listed copies take over, by copy
// ID: each takes one of the same name that the same series listed until
// recently and lists no more (the source changed its key). Chapters in current
// still have a copy listed; those taken are added to it.
//
// Copies pair by upload date first, all of them, so that a copy without a
// match can't take the chapter of one further down the list. What the dates
// leave open goes by order: a new chapter is usually listed at the newer end
// of a list, so pairing starts at the older end, and copies left over there
// are the new ones. A list runs newest first, unless oldestFirst has its
// series. Each takes from the chapters listed last (known holds those first,
// in list order) the one nearest the older end.
func movedExtras(known []extraCopy, added []Variant, oldestFirst map[uuid.UUID]bool, current map[uuid.UUID]bool, now time.Time) map[uuid.UUID]uuid.UUID {
	moved := map[uuid.UUID]uuid.UUID{}
	ordered := olderEndFirst(added, oldestFirst)
	for _, byDate := range []bool{true, false} {
		for _, v := range ordered {
			if _, ok := moved[v.ID]; ok || byDate && v.UploadedAt == nil {
				continue
			}
			name := extraNameOf(v.Volume, v.Name, v.Number)
			var best *extraCopy
			for i := range known {
				k := &known[i]
				if k.present || k.seriesID != v.SeriesID || current[k.chapterID] || now.Sub(k.lastSeen) > movedWithin || !k.name.same(name) {
					continue
				}
				if byDate && (k.uploadedAt == nil || !v.UploadedAt.Equal(*k.uploadedAt)) {
					continue
				}
				if best != nil {
					if !k.lastSeen.Equal(best.lastSeen) {
						break
					}
					if oldestFirst[v.SeriesID] {
						continue
					}
				}
				best = k
			}
			if best != nil {
				moved[v.ID], current[best.chapterID] = best.chapterID, true
			}
		}
	}
	return moved
}

// olderEndFirst puts each series' copies, given in list order, in the order
// from the older end of its list.
func olderEndFirst(vs []Variant, oldestFirst map[uuid.UUID]bool) []Variant {
	out := make([]Variant, 0, len(vs))
	for _, v := range slices.Backward(vs) {
		if !oldestFirst[v.SeriesID] {
			out = append(out, v)
		}
	}
	for _, v := range vs {
		if oldestFirst[v.SeriesID] {
			out = append(out, v)
		}
	}
	return out
}

// oldestFirstSeries finds the series whose list runs oldest first. Sources
// are asked for newest first but not all can be relied on, so the numbered
// chapters are looked at: a series is one when its numbers go up down the
// list more often than down. Without that sign the list is newest first.
func oldestFirstSeries(vs []Variant) map[uuid.UUID]bool {
	listed := slices.Clone(vs)
	slices.SortFunc(listed, func(a, b Variant) int { return cmp.Compare(a.Position, b.Position) })
	last := map[uuid.UUID]float64{}
	up := map[uuid.UUID]int{}
	for _, v := range listed {
		n := NumberOf(v.Number, v.Name)
		if n == nil {
			continue
		}
		if prev, ok := last[v.SeriesID]; ok {
			up[v.SeriesID] += cmp.Compare(*n, prev)
		}
		last[v.SeriesID] = *n
	}
	out := map[uuid.UUID]bool{}
	for series, steps := range up {
		if steps > 0 {
			out[series] = true
		}
	}
	return out
}

// knownExtra reports whether another series has had more chapters of this
// name than the copy's own series: then the copy is one of those, nothing
// new. Copies pair up one to one, so a series listing a second chapter under
// a name lists a new one. Another series counts only while it lists a chapter
// of the name, or did within movedWithin: one it removed long ago is past.
func knownExtra(known []extraCopy, v Variant, now time.Time) bool {
	name := extraNameOf(v.Volume, v.Name, v.Number)
	// Chapters, not copies: a moved chapter has a copy under every key.
	chapters := map[uuid.UUID]map[uuid.UUID]bool{}
	recent := map[uuid.UUID]bool{}
	for _, k := range known {
		if k.name.same(name) {
			if chapters[k.seriesID] == nil {
				chapters[k.seriesID] = map[uuid.UUID]bool{}
			}
			chapters[k.seriesID][k.chapterID] = true
			if k.present || now.Sub(k.lastSeen) <= movedWithin {
				recent[k.seriesID] = true
			}
		}
	}
	for series, other := range chapters {
		if recent[series] && len(other) > len(chapters[v.SeriesID]) {
			return true
		}
	}
	return false
}
