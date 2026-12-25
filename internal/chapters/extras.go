// SPDX-License-Identifier: GPL-3.0-or-later

package chapters

import (
	"strings"
	"unicode"

	"github.com/google/uuid"
)

// Chapters without a number can't be matched across copies by number, and
// each is a chapter of its own, kept under the source chapter it came from.
// So that a copy of one the work already has isn't taken for a new chapter,
// they are also compared by name and volume.

// extraName is what an unnumbered chapter is compared by.
type extraName struct{ name, volume string }

// extraNameOf reads a chapter's name for comparing: its words, without
// case, punctuation, volume and bracketed scanlator tags. The name is
// empty when nothing is left, which matches nothing.
func extraNameOf(volume, name string) extraName {
	rest := bracketRe.ReplaceAllString(name, " ")
	for _, re := range volumeRe {
		rest = re.ReplaceAllString(rest, " ")
	}
	words := strings.FieldsFunc(strings.ToLower(rest), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) })
	return extraName{name: strings.Join(words, " "), volume: VolumeOf(volume, name)}
}

// same reports whether two names are of one chapter. Sources often leave
// the volume out, so only two volumes that differ tell them apart.
func (a extraName) same(b extraName) bool {
	return a.name != "" && a.name == b.name && (a.volume == "" || b.volume == "" || a.volume == b.volume)
}

// extraCopy is a source's copy of an unnumbered chapter.
type extraCopy struct {
	chapterID, seriesID uuid.UUID
	name                extraName
	// present: the source still lists it.
	present bool
}

// movedExtra finds the chapter that a newly listed copy takes over: one of
// the same name that the same series listed before and lists no more (the
// source changed its key). Chapters in current still have a copy listed.
func movedExtra(known []extraCopy, v Variant, current map[uuid.UUID]bool) (uuid.UUID, bool) {
	name := extraNameOf(v.Volume, v.Name)
	for _, k := range known {
		if !k.present && k.seriesID == v.SeriesID && !current[k.chapterID] && k.name.same(name) {
			return k.chapterID, true
		}
	}
	return uuid.Nil, false
}

// knownExtra reports whether another series has had more chapters of this
// name than the copy's own series: then the copy is one of those, nothing
// new. Copies pair up one to one, so a series listing a second chapter under
// a name lists a new one.
func knownExtra(known []extraCopy, v Variant) bool {
	name := extraNameOf(v.Volume, v.Name)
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
