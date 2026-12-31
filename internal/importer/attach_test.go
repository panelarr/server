// SPDX-License-Identifier: GPL-3.0-or-later

package importer

import (
	"fmt"
	"testing"

	"github.com/panelarr/server/internal/store/db"
)

// Chapters that wait again once their series is attached take their notes
// out of its message, and what stays unplaced is told once.
func TestReviveChaptersNotes(t *testing.T) {
	t.Parallel()
	notPlaced := func(n int) string { return fmt.Sprintf(whyNotPlacedFmt, n) }
	const two = `[{"key":"a","number":1},{"key":"b","number":2}]`
	for name, c := range map[string]struct {
		chapters, waiting string
		pending, unplaced int32
		message, want     string
	}{
		"waiting at a resting source": {
			chapters: `[{"key":"a","number":1},{"key":"x","number":-1}]`, waiting: `[{"key":"a","number":1}]`,
			pending: 1, unplaced: 1, message: joinMessage(whyResting, "kept"), want: "kept",
		},
		"given up at a resting source": {
			chapters: two, waiting: two, unplaced: 2, message: fmt.Sprintf(whyRestedFmt, 2),
		},
		"given up at a resting source, one unplaced before": {
			chapters: two, waiting: two, unplaced: 3,
			message: joinMessage(notPlaced(1), fmt.Sprintf(whyRestedFmt, 2)), want: notPlaced(1),
		},
		"given up": {chapters: two, waiting: two, unplaced: 2, message: notPlaced(2)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cur := db.ImportItem{Chapters: []byte(c.chapters), PendingChapters: []byte(c.waiting), Pending: c.pending, Unplaced: c.unplaced}
			set := db.SetImportItemAttachParams{SourceID: "s", Message: c.message, Unplaced: c.unplaced}
			if err := reviveChapters(&set, cur); err != nil {
				t.Fatal(err)
			}
			if set.Message != c.want {
				t.Errorf("message %q, want %q", set.Message, c.want)
			}
		})
	}
}
