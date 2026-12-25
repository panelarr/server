// SPDX-License-Identifier: GPL-3.0-or-later

package chapters

import (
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

// movedExtra finds the chapter that a newly listed copy takes over: one of
// the same name that the same series listed until recently and lists no more
// (the source changed its key). Chapters in current still have a copy listed.
// Of several, it is the first with the copy's upload date, or else the first
// in known, which is in list order: copies that move together keep theirs.
func movedExtra(known []extraCopy, v Variant, current map[uuid.UUID]bool, now time.Time) (uuid.UUID, bool) {
	name := extraNameOf(v.Volume, v.Name, v.Number)
	first := uuid.Nil
	for _, k := range known {
		if k.present || k.seriesID != v.SeriesID || current[k.chapterID] || now.Sub(k.lastSeen) > movedWithin || !k.name.same(name) {
			continue
		}
		if v.UploadedAt != nil && k.uploadedAt != nil && v.UploadedAt.Equal(*k.uploadedAt) {
			return k.chapterID, true
		}
		if first == uuid.Nil {
			first = k.chapterID
		}
	}
	return first, first != uuid.Nil
}

// knownExtra reports whether another series has had more chapters of this
// name than the copy's own series: then the copy is one of those, nothing
// new. Copies pair up one to one, so a series listing a second chapter under
// a name lists a new one.
func knownExtra(known []extraCopy, v Variant) bool {
	name := extraNameOf(v.Volume, v.Name, v.Number)
	// Chapters, not copies: a moved chapter has a copy under every key.
	chapters := map[uuid.UUID]map[uuid.UUID]bool{}
	for _, k := range known {
		if k.name.same(name) {
			if chapters[k.seriesID] == nil {
				chapters[k.seriesID] = map[uuid.UUID]bool{}
			}
			chapters[k.seriesID][k.chapterID] = true
		}
	}
	for _, other := range chapters {
		if len(other) > len(chapters[v.SeriesID]) {
			return true
		}
	}
	return false
}
