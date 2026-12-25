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
	if !knownExtra(known, v) {
		t.Error("another series' copy is new")
	}
	// The second series already has its copy of that one: another is new,
	// however many keys the first one has had.
	known = append(known, extraCopy{chapterID: uuid.New(), seriesID: two, name: name, present: true})
	if knownExtra(known, v) {
		t.Error("a second chapter of the name isn't new")
	}

	now := time.Now()
	gone := []extraCopy{{chapterID: ch, seriesID: one, name: name, lastSeen: now}}
	v.SeriesID = one
	if id, ok := movedExtra(gone, v, map[uuid.UUID]bool{}, now); !ok || id != ch {
		t.Error("a moved copy isn't recognised")
	}
	if _, ok := movedExtra(gone, v, map[uuid.UUID]bool{ch: true}, now); ok {
		t.Error("took a chapter another copy stands for")
	}
	v.SeriesID = two
	if _, ok := movedExtra(gone, v, map[uuid.UUID]bool{}, now); ok {
		t.Error("took another series' chapter")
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
		if _, ok := movedExtra(known, v, map[uuid.UUID]bool{}, now); ok != c.moved {
			t.Errorf("gone %v: moved %v", c.ago, ok)
		}
	}
}

// Copies of one name that move together keep their own chapters: by upload
// date, or else by their place in the list.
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
	if id, _ := movedExtra(known, v, map[uuid.UUID]bool{}, now); id != b {
		t.Error("not paired by upload date")
	}
	v.UploadedAt = nil
	if id, _ := movedExtra(known, v, map[uuid.UUID]bool{}, now); id != a {
		t.Error("not paired by list order")
	}
}
