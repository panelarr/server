// SPDX-License-Identifier: GPL-3.0-or-later

package chapters

import (
	"testing"
	"time"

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
		{"Extra [Part 1]", "Extra [Part 2]", false},
		{"Extra [Part 1]", "extra [part 1] [Group]", true},
	} {
		if got := extraNameOf("", c.a, nil).same(extraNameOf("", c.b, nil)); got != c.same {
			t.Errorf("%q and %q: same %v", c.a, c.b, got)
		}
	}
}

func TestMovedAndKnownExtras(t *testing.T) {
	t.Parallel()
	one, two, ch := uuid.New(), uuid.New(), uuid.New()
	name := extraNameOf("", "Extra", nil)
	// One chapter of the first series, moved once already.
	known := []extraCopy{
		{chapterID: ch, seriesID: one, name: name},
		{chapterID: ch, seriesID: one, name: name, present: true},
	}
	v := Variant{SeriesID: two, Name: "Extra"}
	now := time.Now()
	if !knownExtra(known, v, now) {
		t.Error("another series' copy is new")
	}
	// The second series already has its copy of that one: another is new,
	// however many keys the first one has had.
	known = append(known, extraCopy{chapterID: uuid.New(), seriesID: two, name: name, present: true})
	if knownExtra(known, v, now) {
		t.Error("a second chapter of the name isn't new")
	}

	gone := []extraCopy{{chapterID: ch, seriesID: one, name: name, lastSeen: now}}
	v.SeriesID = one
	if id, ok := movedOne(gone, v, map[uuid.UUID]bool{}, now); !ok || id != ch {
		t.Error("a moved copy isn't recognised")
	}
	if _, ok := movedOne(gone, v, map[uuid.UUID]bool{ch: true}, now); ok {
		t.Error("took a chapter another copy stands for")
	}
	v.SeriesID = two
	if _, ok := movedOne(gone, v, map[uuid.UUID]bool{}, now); ok {
		t.Error("took another series' chapter")
	}
}

// movedOne is movedExtras for a single new copy.
func movedOne(known []extraCopy, v Variant, current map[uuid.UUID]bool, now time.Time) (uuid.UUID, bool) {
	id, ok := movedExtras(known, []Variant{v}, nil, current, now)[v.ID]
	return id, ok
}

// Another series' special counts while it lists one of the name, or did
// recently, and then with all it has had: it may have replaced some.
func TestKnownExtraOnlyWhileListed(t *testing.T) {
	t.Parallel()
	one, two, now := uuid.New(), uuid.New(), time.Now()
	name := extraNameOf("", "Notice", nil)
	v := Variant{SeriesID: two, Name: "Notice"}
	for _, c := range []struct {
		ago   time.Duration
		known bool
	}{{6 * 24 * time.Hour, true}, {8 * 24 * time.Hour, false}} {
		known := []extraCopy{{chapterID: uuid.New(), seriesID: one, name: name, lastSeen: now.Add(-c.ago)}}
		if knownExtra(known, v, now) != c.known {
			t.Errorf("gone %v: known %v", c.ago, !c.known)
		}
	}
	// The second series has one, the first replaced its own a long time ago.
	known := []extraCopy{
		{chapterID: uuid.New(), seriesID: one, name: name, lastSeen: now.Add(-60 * 24 * time.Hour)},
		{chapterID: uuid.New(), seriesID: one, name: name, present: true},
		{chapterID: uuid.New(), seriesID: two, name: name, present: true},
	}
	if !knownExtra(known, v, now) {
		t.Error("the second copy of a replaced notice is new")
	}
}

// A chapter listed under a name long after one of it went is another one.
func TestMovedExtraOnlyRecently(t *testing.T) {
	t.Parallel()
	series, ch, now := uuid.New(), uuid.New(), time.Now()
	v := Variant{SeriesID: series, Name: "Notice"}
	for _, c := range []struct {
		ago   time.Duration
		moved bool
	}{{time.Hour, true}, {6 * 24 * time.Hour, true}, {8 * 24 * time.Hour, false}} {
		known := []extraCopy{{chapterID: ch, seriesID: series, name: extraNameOf("", "Notice", nil), lastSeen: now.Add(-c.ago)}}
		if _, ok := movedOne(known, v, map[uuid.UUID]bool{}, now); ok != c.moved {
			t.Errorf("gone %v: moved %v", c.ago, ok)
		}
	}
}

// Copies of one name that move together keep their own chapters: by upload
// date, or else by their place in the list, counted from its older end. A
// single copy without a date therefore takes the lower chapter of two: the
// upper place is where a new chapter appears.
func TestMovedExtraPairs(t *testing.T) {
	t.Parallel()
	series, a, b, now := uuid.New(), uuid.New(), uuid.New(), time.Now()
	old, recent := now.Add(-48*time.Hour), now.Add(-24*time.Hour)
	name := extraNameOf("", "Extra", nil)
	known := []extraCopy{
		{chapterID: a, seriesID: series, name: name, lastSeen: now, uploadedAt: &recent},
		{chapterID: b, seriesID: series, name: name, lastSeen: now, uploadedAt: &old},
	}
	v := Variant{SeriesID: series, Name: "Extra", UploadedAt: &old}
	if id, _ := movedOne(known, v, map[uuid.UUID]bool{}, now); id != b {
		t.Error("not paired by upload date")
	}
	v.UploadedAt = nil
	if id, _ := movedOne(known, v, map[uuid.UUID]bool{}, now); id != b {
		t.Error("not paired from the bottom of the list")
	}
	if id := movedExtras(known, []Variant{v}, map[uuid.UUID]bool{series: true}, map[uuid.UUID]bool{}, now)[v.ID]; id != a {
		t.Error("an oldest-first list isn't paired from its top")
	}
}

// A list is oldest first only when its numbered chapters say so.
func TestOldestFirstSeries(t *testing.T) {
	t.Parallel()
	series := uuid.New()
	for _, c := range []struct {
		names  []string
		oldest bool
	}{
		{[]string{"Chapter 1", "Extra", "Chapter 2", "Chapter 3"}, true},
		{[]string{"Chapter 3", "Extra", "Chapter 2", "Chapter 1"}, false},
		// Numbers that start again in each volume.
		{[]string{"Chapter 1", "Chapter 2", "Chapter 3", "Chapter 1", "Chapter 2"}, true},
		{[]string{"Chapter 2", "Chapter 1", "Chapter 3", "Chapter 2", "Chapter 1"}, false},
		// No sign: as sources are asked to list.
		{[]string{"Extra", "Chapter 1", "Extra"}, false},
		{[]string{"Chapter 1", "Chapter 1"}, false},
		{nil, false},
	} {
		// Given out of order: the position is what counts.
		var vs []Variant
		for i, name := range c.names {
			vs = append([]Variant{{SeriesID: series, Name: name, Position: int32(i)}}, vs...) //nolint:gosec // small
		}
		if got := oldestFirstSeries(vs)[series]; got != c.oldest {
			t.Errorf("%q: oldest first %v", c.names, got)
		}
	}
}
