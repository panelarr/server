// SPDX-License-Identifier: GPL-3.0-or-later

package updates

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
)

// TestConditions tries every condition alone and combined, with works that
// differ in one thing each.
func TestConditions(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	names := map[uuid.UUID]string{}
	add := func(name, status string, started, auto bool) {
		w, s := f.work(name, status, f.alice)
		names[s] = name
		if started {
			f.reads(f.alice, w)
		}
		if auto {
			f.exec(`UPDATE library_entries SET auto_download = true WHERE work_id = $1`, w)
		}
	}
	add("started", "releasing", true, false)
	add("started-hiatus", "hiatus", true, false)
	add("started-no-status", "", true, false)
	add("started-unknown", "unknown", true, false)
	add("started-completed", "completed", true, false)
	add("started-cancelled", "cancelled", true, false)
	add("untouched", "releasing", false, false)
	add("untouched-unknown", "unknown", false, false)
	add("untouched-completed", "completed", false, false)
	add("auto-completed", "completed", false, true)
	// Not in anyone's library, and not attached: never checked.
	_, s := f.work("nobody's", "releasing")
	names[s] = "nobody's"
	w, s := f.work("detached", "releasing", f.alice)
	names[s] = "detached"
	f.reads(f.alice, w)
	f.exec(`UPDATE source_series SET state = 'candidate' WHERE id = $1`, s)

	started := []string{"started", "started-hiatus", "started-no-status", "started-unknown", "started-completed", "started-cancelled"}
	going := []string{"started", "started-hiatus", "started-no-status", "started-unknown", "untouched", "untouched-unknown"}
	for _, c := range []struct {
		name string
		c    Conditions
		want []string
	}{
		{"default", DefaultSettings.Conditions, []string{"started", "started-hiatus", "started-no-status", "started-unknown", "auto-completed"}},
		{"both, all", Conditions{Match: MatchAll, Started: true, NotCompleted: true}, []string{"started", "started-hiatus", "started-no-status", "started-unknown"}},
		{"both, any", Conditions{Match: MatchAny, Started: true, NotCompleted: true}, append([]string{"started-completed", "started-cancelled"}, going...)},
		{"both, any, auto", Conditions{Match: MatchAny, Started: true, NotCompleted: true, AutoDownload: true}, append([]string{"started-completed", "started-cancelled", "auto-completed"}, going...)},
		{"started, all", Conditions{Match: MatchAll, Started: true}, started},
		{"started, any", Conditions{Match: MatchAny, Started: true}, started},
		{"not completed, all", Conditions{Match: MatchAll, NotCompleted: true}, going},
		{"not completed, any", Conditions{Match: MatchAny, NotCompleted: true}, going},
		{"auto, all", Conditions{Match: MatchAll, AutoDownload: true}, []string{"auto-completed"}},
		{"auto, any", Conditions{Match: MatchAny, AutoDownload: true}, []string{"auto-completed"}},
		{"an expression alone", Conditions{Match: MatchAll, Expression: "status == \"completed\""}, []string{"started-completed", "untouched-completed", "auto-completed"}},
		{"an expression and started", Conditions{Match: MatchAll, Started: true, Expression: "status == \"completed\""}, []string{"started-completed"}},
		{"an expression narrows auto, too", Conditions{Match: MatchAll, Started: true, AutoDownload: true, Expression: "status != \"completed\""}, []string{"started", "started-hiatus", "started-no-status", "started-unknown", "started-cancelled"}},
		{"an expression nothing meets", Conditions{Match: MatchAny, Started: true, NotCompleted: true, AutoDownload: true, Expression: "chapters > 1000"}, nil},
	} {
		// With an expression the others are decided in Go: one that is always
		// true has to give the same works as none.
		for _, e := range []string{c.c.Expression, "true"} {
			if e == "true" && c.c.Expression != "" {
				continue
			}
			set := DefaultSettings
			set.Conditions = c.c
			set.Conditions.Expression = e
			if err := f.s.SetSettings(context.Background(), uuid.Nil, set); err != nil {
				t.Fatal(err)
			}
			for _, run := range []uuid.UUID{f.everyone(KindReading).ID, f.own(f.alice, KindReading).ID} {
				got := f.items(run)
				for _, n := range c.want {
					found := false
					for id := range got {
						if names[id] == n {
							found = true
							delete(got, id)
						}
					}
					if !found {
						t.Errorf("%s, %q: %s isn't checked", c.name, e, n)
					}
				}
				for id := range got {
					t.Errorf("%s, %q: %s is checked", c.name, e, names[id])
				}
			}
			f.exec(`UPDATE update_runs SET state = 'finished', finished_at = now()`)
		}
	}
	// A full one checks every followed work, whatever the conditions.
	if n := len(f.items(f.everyone(KindFull).ID)); n != 10 {
		t.Errorf("a full run checks %d series", n)
	}
}

// TestWhoseReading: a run for everyone goes by each person's own entry, and a
// person's run by theirs only.
func TestWhoseReading(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	w, shared := f.work("Shared", "releasing", f.alice, f.bob)
	f.reads(f.alice, w)
	w, autoS := f.work("Auto", "completed", f.alice, f.bob)
	f.exec(`UPDATE library_entries SET auto_download = true WHERE work_id = $1 AND user_id = $2`, w, f.alice)
	// Alice read it and took it out of her library: nobody who has it started it.
	w, left := f.work("Left", "releasing", f.bob)
	f.reads(f.alice, w)

	if got := f.items(f.everyone(KindReading).ID); len(got) != 2 || !got[shared] || !got[autoS] {
		t.Errorf("everyone's reading run checks %v", got)
	}
	if got := f.items(f.own(f.alice, KindReading).ID); len(got) != 2 || !got[shared] || !got[autoS] {
		t.Errorf("alice's reading run checks %v", got)
	}
	bobs := f.own(f.bob, KindReading)
	if got := f.items(bobs.ID); len(got) != 0 || bobs.State != StateFinished {
		t.Errorf("bob's reading run checks %v, %s", got, bobs.State)
	}
	if got := f.items(f.own(f.bob, KindFull).ID); len(got) != 3 || !got[left] {
		t.Errorf("bob's full run checks %v", got)
	}
}

// TestOwnRunSeesOnlyVisibleWorks: what the caller may not see isn't checked.
func TestOwnRunSeesOnlyVisibleWorks(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	w, s := f.work("Seen", "releasing", f.alice)
	f.work("Hidden", "releasing", f.alice)
	foreign, _ := f.work("Bob's", "releasing", f.bob)
	r, err := f.s.Start(context.Background(), Start{Kind: KindFull, User: f.alice, Works: []uuid.UUID{w, foreign}})
	if err != nil {
		t.Fatal(err)
	}
	if got := f.items(r.ID); len(got) != 1 || !got[s] {
		t.Errorf("checks %v", got)
	}
}

func TestSettings(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	if got, err := f.s.Settings(ctx); err != nil || got != DefaultSettings {
		t.Fatalf("%+v %v", got, err)
	}
	for field, change := range map[string]func(*Settings){
		"reading.interval_hours": func(s *Settings) { s.Reading.IntervalHours = 0 },
		"full.interval_hours":    func(s *Settings) { s.Full.IntervalHours = 169 },
		"conditions.match":       func(s *Settings) { s.Conditions.Match = "" },
		"conditions":             func(s *Settings) { s.Conditions = Conditions{Match: MatchAll} },
	} {
		set := DefaultSettings
		change(&set)
		var bad *SettingsError
		if err := f.s.SetSettings(ctx, uuid.Nil, set); !errors.As(err, &bad) || bad.Field != field {
			t.Errorf("%s: %v", field, err)
		}
	}
	set := DefaultSettings
	set.Reading, set.Conditions.Match = Schedule{Enabled: false, IntervalHours: 1}, MatchAny
	if err := f.s.SetSettings(ctx, uuid.Nil, set); err != nil {
		t.Fatal(err)
	}
	if got, err := f.s.Settings(ctx); err != nil || got != set {
		t.Fatalf("%+v %v", got, err)
	}
}
