// SPDX-License-Identifier: GPL-3.0-or-later

package importer

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"

	sourcev1 "github.com/panelarr/source-api/gen/panelarr/source/v1"
	"github.com/panelarr/source-api/sdk/plugin"

	"github.com/panelarr/server/internal/library"
	"github.com/panelarr/server/internal/plugins"
	"github.com/panelarr/server/internal/store/db"
)

// When a preview or an apply stops asking a source that doesn't answer. A
// read that hangs holds the import, a slot of the source and a preview
// place for minutes, so a few in a row are enough. A source that refuses at
// once costs hardly anything, and may only be restarting: it takes many
// refusals over some time. Any answer starts both counts anew.
const (
	// maxHungReads in a row without an answer in time.
	maxHungReads = 3
	// maxFailedReads in a row, hung or refused, over at least failingFor.
	maxFailedReads = 20
	failingFor     = 2 * time.Minute
)

// summaryStreaks is the key of an import's summary with the failed reads in
// a row of each source in this run. The server alone reads it, as it does
// unanswered_series: the series a source was asked for in vain, which are
// asked for after the others, so one that always hangs holds up none of
// them.
const summaryStreaks = "source_streaks"

// errGivenUp: the run stopped asking the source.
var errGivenUp = errors.New("importer: the source had stopped answering")

type sourceStreak struct {
	Failed int        `json:"failed,omitempty"`
	Hung   int        `json:"hung,omitempty"`
	Since  *time.Time `json:"since,omitempty"`
	// GivenUp stays for the rest of the run.
	GivenUp bool `json:"given_up,omitempty"`
}

type internalSummary struct {
	Streaks    map[string]sourceStreak `json:"source_streaks"`
	Unanswered []int32                 `json:"unanswered_series"`
}

func internalOf(imp db.Import) internalSummary {
	var sum internalSummary
	// A summary that can't be read only loses what it knew.
	_ = json.Unmarshal(imp.Summary, &sum)
	if sum.Streaks == nil {
		sum.Streaks = map[string]sourceStreak{}
	}
	return sum
}

// SetFailingFor changes how long refusals must go on before a run stops
// asking a source, before the server serves.
func (s *Service) SetFailingFor(d time.Duration) { s.failingFor = d }

// noSuchSeries: the source answered, and has no series by that key.
func noSuchSeries(err error) bool {
	var pe *plugin.Error
	return errors.As(err, &pe) && (pe.Reason == plugin.ReasonNotFound || pe.Code == plugin.CodeNotFound)
}

type seriesRead = func(context.Context, plugins.Viewer, library.SourceRef) (*sourcev1.Series, error)

// patient is read for one run of an import: it stops asking a source that
// doesn't answer, and then fails with errGivenUp. What it knows is kept on
// the import, so a restart doesn't start the counting anew.
func (s *Service) patient(importID uuid.UUID, streaks map[string]sourceStreak, read seriesRead) seriesRead {
	return func(ctx context.Context, v plugins.Viewer, ref library.SourceRef) (*sourcev1.Series, error) {
		st := streaks[ref.SourceID]
		if st.GivenUp {
			return nil, errGivenUp
		}
		se, err := read(ctx, v, ref)
		if ctx.Err() != nil {
			return se, err
		}
		if err == nil || noSuchSeries(err) {
			if st.Failed == 0 {
				return se, err
			}
			delete(streaks, ref.SourceID)
		} else {
			now := s.now()
			if st.Failed == 0 {
				st.Since = &now
			}
			st.Failed++
			if errors.Is(err, library.ErrSourceSilent) {
				st.Hung++
			}
			st.GivenUp = st.Hung >= maxHungReads || (st.Failed >= maxFailedReads && now.Sub(*st.Since) >= s.failingFor)
			if st.GivenUp {
				s.log.WarnContext(ctx, "import: the source doesn't answer, not asking it any more in this run",
					"import", importID, "source", ref.SourceID, "failed", st.Failed, "hung", st.Hung)
			}
			streaks[ref.SourceID] = st
		}
		raw, jerr := json.Marshal(streaks)
		if jerr == nil {
			jerr = s.st.SetImportSummaryKey(ctx, db.SetImportSummaryKeyParams{ID: importID, Key: summaryStreaks, Value: raw})
		}
		if jerr != nil {
			s.log.WarnContext(ctx, "import: keep a source's failed reads", "import", importID, "err", jerr)
		}
		return se, err
	}
}

// noteUnanswered records that a source was asked for a series in vain.
func (s *Service) noteUnanswered(ctx context.Context, importID uuid.UUID, idx int32) {
	// Also when the caller has left meanwhile.
	ctx = context.WithoutCancel(ctx)
	if err := s.st.AddImportUnanswered(ctx, db.AddImportUnansweredParams{ID: importID, Idx: idx}); err != nil {
		s.log.WarnContext(ctx, "import: keep an unanswered series", "import", importID, "idx", idx, "err", err)
	}
}
