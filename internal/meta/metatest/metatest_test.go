// SPDX-License-Identifier: GPL-3.0-or-later

package metatest

import (
	"context"
	"testing"

	"connectrpc.com/connect"

	metav1 "github.com/panelarr/meta/gen/panelarr/meta/v1"
	metadatav1 "github.com/panelarr/meta/gen/panelarr/metadata/v1"
)

// An answer is sent after the fake's lock is released, so changing an entry
// must leave the answers that hold it alone.
func TestSetRatingLeavesAnswersAlone(t *testing.T) {
	t.Parallel()
	f := New(t)
	f.AddEntry(&metav1.Entry{Id: "e1", ContentRating: metadatav1.ContentRating_CONTENT_RATING_SAFE})
	get := func() *metav1.Entry {
		t.Helper()
		res, err := (&metaHandler{f: f}).GetEntry(context.Background(), connect.NewRequest(&metav1.GetEntryRequest{Id: "e1"}))
		if err != nil {
			t.Fatal(err)
		}
		return res.Msg.GetEntry()
	}
	before := get()
	f.SetRating("e1", metadatav1.ContentRating_CONTENT_RATING_EROTIC)
	if got := before.GetContentRating(); got != metadatav1.ContentRating_CONTENT_RATING_SAFE {
		t.Errorf("an answer given before changed to %v", got)
	}
	if got := get().GetContentRating(); got != metadatav1.ContentRating_CONTENT_RATING_EROTIC {
		t.Errorf("read after the change: %v", got)
	}
}
