// SPDX-License-Identifier: GPL-3.0-or-later

package updates

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/panelarr/server/internal/expression"
	"github.com/panelarr/server/internal/limits"
)

func (f *fixture) conditions(c Conditions) {
	f.t.Helper()
	set := DefaultSettings
	set.Conditions = c
	if err := f.s.SetSettings(context.Background(), uuid.Nil, set); err != nil {
		f.t.Fatal(err)
	}
}

// TestExpressionForEachPerson: in a run for everyone the expression and the
// other conditions hold for one and the same person, and works a person may not
// see don't count for them.
func TestExpressionForEachPerson(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	// Alice started it, and Bob has the bookmark: nobody has both.
	split, splitS := f.work("Split", "releasing", f.alice, f.bob)
	f.reads(f.alice, split)
	f.exec(`INSERT INTO bookmarks (user_id, chapter_id, work_id) SELECT $1, id, work_id FROM chapters WHERE work_id = $2`, f.bob, split)
	// Bob has both.
	both, bothS := f.work("Both", "releasing", f.alice, f.bob)
	f.reads(f.bob, both)
	f.exec(`INSERT INTO bookmarks (user_id, chapter_id, work_id) SELECT $1, id, work_id FROM chapters WHERE work_id = $2`, f.bob, both)
	// So he has here, but it is above what he may see.
	hidden, hiddenS := f.work("Hidden", "releasing", f.bob)
	f.exec(`UPDATE works SET content_rating = 'pornographic' WHERE id = $1`, hidden)
	f.reads(f.bob, hidden)
	f.exec(`INSERT INTO bookmarks (user_id, chapter_id, work_id) SELECT $1, id, work_id FROM chapters WHERE work_id = $2`, f.bob, hidden)

	for _, c := range []Conditions{
		{Match: MatchAll, Started: true, Expression: "bookmarks > 0"},
		{Match: MatchAll, Expression: "started && bookmarks > 0"},
	} {
		f.conditions(c)
		got := f.items(f.everyone(KindReading).ID)
		if len(got) != 1 || !got[bothS] || got[splitS] || got[hiddenS] {
			t.Errorf("%+v: everyone's %v", c, got)
		}
		if got := f.items(f.own(f.alice, KindReading).ID); len(got) != 0 {
			t.Errorf("%+v: alice's %v", c, got)
		}
		if got := f.items(f.own(f.bob, KindReading).ID); len(got) != 1 || !got[bothS] {
			t.Errorf("%+v: bob's %v", c, got)
		}
		f.exec(`UPDATE update_runs SET state = 'finished', finished_at = now()`)
	}
	// Only works the caller may see, as told by who starts it.
	f.conditions(Conditions{Match: MatchAll, Expression: "true"})
	r, err := f.s.Start(context.Background(), Start{Kind: KindReading, User: f.alice, Works: []uuid.UUID{split}})
	if err != nil {
		t.Fatal(err)
	}
	if got := f.items(r.ID); len(got) != 1 || !got[splitS] {
		t.Errorf("one visible work: %v", got)
	}
	// Full ones don't ask it.
	if got := f.items(f.everyone(KindFull).ID); len(got) != 3 {
		t.Errorf("full: %v", got)
	}
}

// TestBrokenExpression: conditions that can't be used start no reading update,
// neither one that checks everything, and say so once; full ones go on.
func TestBrokenExpression(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	f.work("A", "releasing", f.alice)
	f.conditions(Conditions{Match: MatchAll, Started: true, Expression: "started"})
	f.exec(`UPDATE settings SET value = jsonb_set(value, '{conditions,expression}', '"started > 1"')`)

	for _, o := range []Start{{Kind: KindReading}, {Kind: KindReading, User: f.alice, By: f.alice}} {
		var bad *ConditionsError
		if _, err := f.s.Start(ctx, o); !errors.As(err, &bad) || bad.Err.Position != 9 {
			t.Errorf("%+v: %v", o, err)
		}
	}
	f.wantHistory("by hand")

	f.look()
	f.wantHistory("the full one starts", "full running schedule", "reading skipped schedule")
	f.endRuns()
	f.ago(KindFull, 7)
	f.ago(KindReading, 7)
	for range 3 {
		f.look()
	}
	f.wantHistory("left out, once", "full finished schedule", "reading skipped schedule", "reading skipped schedule")
	if got := one[string](f, `SELECT conditions->'expression_error'->>'message' FROM update_runs WHERE conditions IS NOT NULL`); got != "> can't compare true or false with a number" {
		t.Errorf("the record says %q", got)
	}
	if n := one[int](f, `SELECT count(*) FROM tasks WHERE state = 'queued'`); n != 0 {
		t.Errorf("%d checks", n)
	}
	f.ago(KindFull, 25)
	f.look()
	f.wantHistory("the next day", "full finished schedule", "reading skipped schedule", "reading skipped schedule", "full running schedule")
	f.endRuns()

	// Corrected, it runs at its next time.
	f.conditions(Conditions{Match: MatchAll, Expression: "!started"})
	f.ago(KindReading, 7)
	f.look()
	if h := f.history(); h[len(h)-1] != "reading running schedule" && h[1] != "reading running schedule" {
		t.Errorf("corrected: %q", h)
	}
}

// TestSlowExpression: one that takes too long is like one that is wrong.
func TestSlowExpression(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.work("A", "releasing", f.alice)
	f.conditions(Conditions{Match: MatchAll, Expression: "started"})
	f.s.SetMatcher(func(context.Context, uuid.UUID, uuid.UUID, *expression.Expression) ([]expression.Work, error) {
		return nil, &expression.Error{Message: "slow"}
	})
	set := DefaultSettings
	set.Full.Enabled = false
	set.Conditions = Conditions{Match: MatchAll, Expression: "started"}
	if err := f.s.SetSettings(context.Background(), uuid.Nil, set); err != nil {
		t.Fatal(err)
	}
	f.look()
	f.look()
	f.wantHistory("once", "reading skipped schedule")
}

// TestExpressionInSettings: settings saved before there were expressions still
// work, and a request that doesn't know the expression keeps it.
func TestExpressionInSettings(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	f.exec(`INSERT INTO settings (key, value) VALUES ('updates.schedule', '{"reading": {"enabled": true, "interval_hours": 3}, "full": {"enabled": true, "interval_hours": 24}, "conditions": {"match": "any", "started": true, "not_completed": false, "auto_download": false}}')`)
	got, err := f.s.Settings(ctx)
	if err != nil || got.Conditions != (Conditions{Match: MatchAny, Started: true}) {
		t.Errorf("%+v %v", got, err)
	}
	set := DefaultSettings
	set.Conditions.Expression = "unread > 0"
	if err := f.s.SetSettings(ctx, uuid.Nil, set); err != nil {
		t.Fatal(err)
	}
	other := DefaultSettings
	other.Reading.IntervalHours = 1
	if got, err = f.s.SetOtherSettings(ctx, other); err != nil || got.Conditions.Expression != "unread > 0" || got.Reading.IntervalHours != 1 {
		t.Errorf("%+v %v", got, err)
	}
	set.Conditions.Expression = " "
	if err := f.s.SetSettings(ctx, uuid.Nil, set); err != nil {
		t.Fatal(err)
	}
	if got, err = f.s.Settings(ctx); err != nil || got != DefaultSettings {
		t.Errorf("%+v %v", got, err)
	}
	set.Conditions.Expression = "unread"
	var bad *SettingsError
	if err := f.s.SetSettings(ctx, uuid.Nil, set); !errors.As(err, &bad) || bad.Field != "conditions.expression" {
		t.Errorf("%v", err)
	}
}

// TestWhoAsks: the library is told who waits for it, so that a person's own
// limit counts and the schedule has none; and a refusal starts nothing.
func TestWhoAsks(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	f.work("A", "releasing", f.alice, f.bob)
	var askers, users []uuid.UUID
	seen := map[*expression.Expression]bool{}
	var refuse error
	f.s.SetMatcher(func(_ context.Context, asker, user uuid.UUID, e *expression.Expression) ([]expression.Work, error) {
		askers, users = append(askers, asker), append(users, user)
		seen[e] = true
		return nil, refuse
	})
	set := DefaultSettings
	set.Full.Enabled = false
	set.Conditions = Conditions{Match: MatchAll, Expression: "started"}
	if err := f.s.SetSettings(ctx, f.bob, set); err != nil {
		t.Fatal(err)
	}
	want := func(what string, asker uuid.UUID, n int) {
		t.Helper()
		if len(askers) != n || slices.ContainsFunc(askers, func(id uuid.UUID) bool { return id != asker }) {
			t.Errorf("%s: %v asked for %v", what, askers, users)
		}
		askers, users = nil, nil
		f.endRuns()
	}
	f.look()
	want("the schedule", uuid.Nil, 2)
	if _, err := f.s.Start(ctx, Start{Kind: KindReading, By: f.bob}); err != nil {
		t.Fatal(err)
	}
	want("an admin", f.bob, 2)
	if _, err := f.s.Start(ctx, Start{Kind: KindReading, User: f.alice, By: f.alice}); err != nil {
		t.Fatal(err)
	}
	want("a person", f.alice, 1)
	if len(seen) != 1 {
		t.Errorf("the expression in force was checked %d times", len(seen))
	}

	was := f.history()
	refuse = limits.ErrCrowded
	if _, err := f.s.Start(ctx, Start{Kind: KindReading, User: f.alice, By: f.alice}); !errors.Is(err, limits.ErrCrowded) {
		t.Errorf("too many: %v", err)
	}
	f.wantHistory("after a refusal", was...)

	// Admins who change it have a limit, too; looking at the settings doesn't.
	f.s.checking = limits.NewPeople(1, 1, time.Minute)
	leave, err := f.s.checking.Enter(ctx, f.bob)
	if err != nil {
		t.Fatal(err)
	}
	defer leave()
	set.Conditions.Expression = "!started"
	if err := f.s.SetSettings(ctx, f.bob, set); !errors.Is(err, limits.ErrCrowded) {
		t.Errorf("settings: %v", err)
	}
	if bad := f.s.ExpressionError(set.Conditions); bad != nil {
		t.Errorf("the one in force: %v", bad)
	}
}
