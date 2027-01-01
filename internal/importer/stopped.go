// SPDX-License-Identifier: GPL-3.0-or-later

package importer

import "context"

// A series chosen for after an import was applied is recorded first and applied
// next. In between it is marked (import_items.chosen_at), so that a server that
// stops there doesn't leave it looking chosen for ever: the next start skips it
// and asks for the choice again. It applies nothing itself, as the library and
// the reading may have moved on since. Only marked series are touched. Others
// can look the same and be years old.

// whyStopped is what a series says whose choice a stop left unapplied.
const whyStopped = "the server stopped before this choice was applied: choose again"

// SkipStoppedChoices skips the series whose choice was recorded and neither
// applied nor refused. A server that is applying one just now still does, and
// the message goes with that. Call it at startup. It returns how many it
// skipped.
func (s *Service) SkipStoppedChoices(ctx context.Context) (int64, error) {
	n, err := s.st.SkipStoppedChoices(ctx, whyStopped)
	if err != nil {
		return 0, err
	}
	if n > 0 {
		s.log.InfoContext(ctx, "skipped series whose choice was not applied before a stop", "series", n)
	}
	return n, nil
}
