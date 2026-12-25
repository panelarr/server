// SPDX-License-Identifier: GPL-3.0-or-later

package chapters

import (
	"testing"

	"github.com/google/uuid"
)

func TestExtraNames(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		a, b string
		same bool
	}{
		{"Beach Special", "beach  special!", true},
		{"Vol. 1 Beach Special", "Beach Special [Group]", true},
		{"Vol. 1 Extra", "Volume 01 - Extra", true},
		{"Vol. 1 Extra", "Vol. 2 Extra", false},
		{"Side Story 1", "Side Story 2", false},
		{"Extra (Beach)", "Extra (Winter)", false},
		{"[Group]", "[Group]", false},
	} {
		if got := extraNameOf(VolumeOf("", c.a), c.a).same(extraNameOf(VolumeOf("", c.b), c.b)); got != c.same {
			t.Errorf("%q and %q: same %v", c.a, c.b, got)
		}
	}
}

func TestMovedAndKnownExtras(t *testing.T) {
	t.Parallel()
	one, two, ch := uuid.New(), uuid.New(), uuid.New()
	name := extraNameOf("", "Extra")
	// One chapter of the first series, moved once already.
	known := []extraCopy{
		{chapterID: ch, seriesID: one, name: name},
		{chapterID: ch, seriesID: one, name: name, present: true},
	}
	v := Variant{SeriesID: two, Name: "Extra"}
	if !knownExtra(known, v) {
		t.Error("another series' copy is new")
	}
	// The second series already has its copy of that one: another is new,
	// however many keys the first one has had.
	known = append(known, extraCopy{chapterID: uuid.New(), seriesID: two, name: name, present: true})
	if knownExtra(known, v) {
		t.Error("a second chapter of the name isn't new")
	}

	gone := []extraCopy{{chapterID: ch, seriesID: one, name: name}}
	v.SeriesID = one
	if id, ok := movedExtra(gone, v, map[uuid.UUID]bool{}); !ok || id != ch {
		t.Error("a moved copy isn't recognised")
	}
	if _, ok := movedExtra(gone, v, map[uuid.UUID]bool{ch: true}); ok {
		t.Error("took a chapter another copy stands for")
	}
	v.SeriesID = two
	if _, ok := movedExtra(gone, v, map[uuid.UUID]bool{}); ok {
		t.Error("took another series' chapter")
	}
}
