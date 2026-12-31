// SPDX-License-Identifier: GPL-3.0-or-later

package updates

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/panelarr/server/internal/expression"
	"github.com/panelarr/server/internal/store/db"
)

const settingsKey = "updates.schedule"

// How often a scheduled update may run, in hours.
const (
	MinIntervalHours = 1
	MaxIntervalHours = 7 * 24
)

// How the conditions combine.
const (
	MatchAll = "all"
	MatchAny = "any"
)

// Schedule is when one kind of update for everyone runs.
type Schedule struct {
	Enabled       bool `json:"enabled"`
	IntervalHours int  `json:"interval_hours"`
}

// Conditions choose the works of a reading update.
type Conditions struct {
	// Match says whether Started and NotCompleted must both hold, or one of
	// them, when both are on.
	Match string `json:"match"`
	// Started: a chapter was opened or marked read.
	Started bool `json:"started"`
	// NotCompleted: the publication isn't completed or cancelled. One whose
	// status isn't known counts as going on.
	NotCompleted bool `json:"not_completed"`
	// AutoDownload adds the works whose new chapters are downloaded by
	// themselves, whatever the others say.
	AutoDownload bool `json:"auto_download"`
	// Expression must be true as well, for the same person. With it the
	// others may all be off: then it alone chooses.
	Expression string `json:"expression,omitempty"`
}

// RunConditions are what a run keeps of its conditions.
type RunConditions struct {
	Conditions
	// Error is why they couldn't be used, for a run that was left out.
	Error *expression.Error `json:"expression_error,omitempty"`
}

// simple reports whether one of the conditions beside the expression is on.
func (c Conditions) simple() bool { return c.Started || c.NotCompleted || c.AutoDownload }

// hold reports whether the conditions beside the expression hold for a work of
// a person's library, as SelectUpdateItems decides it without an expression.
func (c Conditions) hold(w expression.Work) bool {
	if !c.simple() || (c.AutoDownload && w.AutoDownload) {
		return true
	}
	started := c.Started && w.Started
	goingOn := c.NotCompleted && w.Status != "completed" && w.Status != "cancelled"
	if c.Match == MatchAny || !c.Started || !c.NotCompleted {
		return started || goingOn
	}
	return started && goingOn
}

// ExpressionError is what is wrong with the expression, or nil.
func (c Conditions) ExpressionError() *expression.Error {
	var bad *expression.Error
	if c.Expression != "" {
		if _, err := expression.Compile(c.Expression); errors.As(err, &bad) {
			return bad
		}
	}
	return nil
}

// Settings are the scheduled updates and what a reading update checks.
type Settings struct {
	Reading    Schedule   `json:"reading"`
	Full       Schedule   `json:"full"`
	Conditions Conditions `json:"conditions"`
}

// DefaultSettings apply until an admin changes them.
var DefaultSettings = Settings{
	Reading:    Schedule{Enabled: true, IntervalHours: 6},
	Full:       Schedule{Enabled: true, IntervalHours: 24},
	Conditions: Conditions{Match: MatchAll, Started: true, NotCompleted: true, AutoDownload: true},
}

// SettingsError is a value that settings can't have.
type SettingsError struct {
	Field, Reason string
	// Position is the character of the field it is about, from 1; 0 without one.
	Position int
}

func (e *SettingsError) Error() string { return "updates: " + e.Field + ": " + e.Reason }

func (s Settings) check() error {
	for _, k := range []struct {
		name string
		s    Schedule
	}{{KindReading, s.Reading}, {KindFull, s.Full}} {
		if k.s.IntervalHours < MinIntervalHours || k.s.IntervalHours > MaxIntervalHours {
			return &SettingsError{Field: k.name + ".interval_hours", Reason: fmt.Sprintf("from %d to %d", MinIntervalHours, MaxIntervalHours)}
		}
	}
	c := s.Conditions
	if c.Match != MatchAll && c.Match != MatchAny {
		return &SettingsError{Field: "conditions.match", Reason: "all or any"}
	}
	if !c.simple() && c.Expression == "" {
		return &SettingsError{Field: "conditions", Reason: "at least one must be on, or no work is ever checked"}
	}
	return nil
}

// Settings returns the settings in force.
func (s *Service) Settings(ctx context.Context) (Settings, error) {
	return settingsIn(ctx, s.st.Queries)
}

func settingsIn(ctx context.Context, q *db.Queries) (Settings, error) {
	raw, err := q.GetSetting(ctx, settingsKey)
	if errors.Is(err, pgx.ErrNoRows) {
		return DefaultSettings, nil
	}
	if err != nil {
		return Settings{}, err
	}
	out := DefaultSettings
	if err := json.Unmarshal(raw, &out); err != nil {
		return Settings{}, fmt.Errorf("updates: read the settings: %w", err)
	}
	return out, nil
}

// SetSettings stores the settings; they apply at once.
func (s *Service) SetSettings(ctx context.Context, v Settings) error {
	if expression.Blank(v.Conditions.Expression) {
		v.Conditions.Expression = ""
	}
	if bad := v.Conditions.ExpressionError(); bad != nil {
		return &SettingsError{Field: "conditions.expression", Reason: bad.Message, Position: bad.Position}
	}
	_, err := s.putSettings(ctx, v, false)
	return err
}

// SetOtherSettings is SetSettings for an app that didn't name the expression,
// perhaps because it doesn't know about it: the stored one stays, also when it
// has stopped working. It returns what is stored now.
func (s *Service) SetOtherSettings(ctx context.Context, v Settings) (Settings, error) {
	return s.putSettings(ctx, v, true)
}

func (s *Service) putSettings(ctx context.Context, v Settings, keepExpression bool) (Settings, error) {
	err := s.st.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		if err := q.LockUpdateRuns(ctx); err != nil {
			return err
		}
		if keepExpression {
			was, err := settingsIn(ctx, q)
			if err != nil {
				return err
			}
			v.Conditions.Expression = was.Conditions.Expression
		}
		if err := v.check(); err != nil {
			return err
		}
		raw, err := json.Marshal(v)
		if err != nil {
			return err
		}
		return q.PutSetting(ctx, db.PutSettingParams{Key: settingsKey, Value: raw})
	})
	if err != nil {
		return Settings{}, err
	}
	s.poke()
	return v, nil
}

// Next is when each kind runs next for everyone; nil when it is turned off.
type Next struct{ Reading, Full *time.Time }

// Next counts from the last recorded run, so a restart doesn't postpone it. An
// update that is due already, or was never made, is due now.
func (s *Service) Next(ctx context.Context) (Next, error) {
	set, err := s.Settings(ctx)
	if err != nil {
		return Next{}, err
	}
	last, err := lastRuns(ctx, s.st.Queries)
	if err != nil {
		return Next{}, err
	}
	now := s.now()
	at := func(kind string, sc Schedule) *time.Time {
		if !sc.Enabled {
			return nil
		}
		t := sc.next(last[kind])
		if t.Before(now) {
			t = now
		}
		return &t
	}
	return Next{Reading: at(KindReading, set.Reading), Full: at(KindFull, set.Full)}, nil
}

// next is when an update is due after last; the zero time without one.
func (sc Schedule) next(last db.UpdateRun) time.Time {
	if last.StartedAt.IsZero() {
		return time.Time{}
	}
	return last.StartedAt.Add(time.Duration(sc.IntervalHours) * time.Hour)
}

func lastRuns(ctx context.Context, q *db.Queries) (map[string]db.UpdateRun, error) {
	rows, err := q.LastUpdateRuns(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]db.UpdateRun, len(rows))
	for _, r := range rows {
		out[r.Kind] = r
	}
	return out, nil
}
