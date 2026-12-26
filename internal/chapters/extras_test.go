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

	gone := []extraCopy{{chapterID: ch, seriesID: one, name: name, untilNow: true, lastSeen: now}}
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
	id, ok := movedExtras(known, []Variant{v}, current, now)[v.ID]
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
		known := []extraCopy{{chapterID: ch, seriesID: series, name: extraNameOf("", "Notice", nil), untilNow: true, lastSeen: now.Add(-c.ago)}}
		if _, ok := movedOne(known, v, map[uuid.UUID]bool{}, now); ok != c.moved {
			t.Errorf("gone %v: moved %v", c.ago, ok)
		}
	}
}

// Copies of one name pair by upload date, and otherwise only when as many
// chapters went as copies came. A single undated copy with two gone used to
// take the one lower in the list; either of them may be the one withdrawn, or
// the copy a new one, so it takes neither.
func TestMovedExtraPairs(t *testing.T) {
	t.Parallel()
	series, a, b, now := uuid.New(), uuid.New(), uuid.New(), time.Now()
	old, recent, other := now.Add(-48*time.Hour), now.Add(-24*time.Hour), now.Add(-time.Hour)
	name := extraNameOf("", "Extra", nil)
	// two lists A above B, with these upload dates.
	two := func(dateA, dateB *time.Time) []extraCopy {
		return []extraCopy{
			{chapterID: a, seriesID: series, name: name, untilNow: true, lastSeen: now, uploadedAt: dateA},
			{chapterID: b, seriesID: series, name: name, untilNow: true, lastSeen: now, uploadedAt: dateB},
		}
	}
	// gone: B's source didn't list it at the check before.
	gone := func(known []extraCopy) []extraCopy {
		known[1].untilNow, known[1].lastSeen = false, now.Add(-24*time.Hour)
		return known
	}
	copies := func(dates ...*time.Time) []Variant {
		var vs []Variant
		for _, at := range dates {
			vs = append(vs, Variant{ID: uuid.New(), SeriesID: series, Name: "Extra", UploadedAt: at})
		}
		return vs
	}
	none := uuid.Nil
	for _, c := range []struct {
		what  string
		known []extraCopy
		added []Variant
		want  []uuid.UUID
	}{
		{"by date", two(&recent, &old), copies(&old), []uuid.UUID{b}},
		{"two went, one came", two(nil, nil), copies(nil), []uuid.UUID{none}},
		{"two went, three came", two(nil, nil), copies(nil, nil, nil), []uuid.UUID{none, none, none}},
		{"as many, in list order", two(nil, nil), copies(nil, nil), []uuid.UUID{a, b}},
		{"one of them gone before", gone(two(nil, nil)), copies(nil, nil), []uuid.UUID{none, none}},
		{"the one listed until now", gone(two(nil, nil)), copies(nil), []uuid.UUID{a}},
		{"by date, gone before", gone(two(&recent, &old)), copies(&old), []uuid.UUID{b}},
		{"a shared date", two(&old, &old), copies(&old, &old), []uuid.UUID{a, b}},
		{"a shared date, one came", two(&old, &old), copies(&old), []uuid.UUID{none}},
		{"a shared date, one gone before", gone(two(&old, &old)), copies(&old, &old), []uuid.UUID{none, none}},
		{"a shared date and a new one", two(&old, &old), copies(&other, &old, &old), []uuid.UUID{none, a, b}},
	} {
		moved := movedExtras(c.known, c.added, map[uuid.UUID]bool{}, now)
		for i, v := range c.added {
			if moved[v.ID] != c.want[i] {
				t.Errorf("%s: copy %d takes %v, want %v (A %v, B %v)", c.what, i, moved[v.ID], c.want[i], a, b)
			}
		}
	}
}

// A copy that leaves the volume out could be a chapter of either volume. It
// takes none while another copy could be only one of them.
func TestMovedExtraWithoutVolume(t *testing.T) {
	t.Parallel()
	series, one, two, now := uuid.New(), uuid.New(), uuid.New(), time.Now()
	known := []extraCopy{
		{chapterID: two, seriesID: series, name: extraNameOf("2", "Extra", nil), untilNow: true, lastSeen: now},
		{chapterID: one, seriesID: series, name: extraNameOf("1", "Extra", nil), untilNow: true, lastSeen: now},
	}
	added := []Variant{{ID: uuid.New(), SeriesID: series, Name: "Extra", Volume: "1"}, {ID: uuid.New(), SeriesID: series, Name: "Extra"}}
	if moved := movedExtras(known, added, map[uuid.UUID]bool{}, now); len(moved) != 0 {
		t.Errorf("paired %v", moved)
	}
}
