// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/panelarr/server/internal/api/apigen"
	"github.com/panelarr/server/internal/events"
)

// blockedWriter stops in the first "wait" event until it is released, and
// counts those written.
type blockedWriter struct {
	header    http.Header
	blocked   chan struct{}
	release   chan struct{}
	waitCount int
}

func (w *blockedWriter) Header() http.Header { return w.header }
func (w *blockedWriter) WriteHeader(int)     {}
func (w *blockedWriter) Flush()              {}
func (w *blockedWriter) Write(b []byte) (int, error) {
	if strings.Contains(string(b), "event: wait\n") {
		if w.waitCount++; w.waitCount == 1 {
			close(w.blocked)
			<-w.release
		}
	}
	return len(b), nil
}

// Events that still wait when the rights change are not written.
func TestEventStreamDropsWaitingEvents(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	admin, _ := h.setupAdmin()
	c, u := h.createUser(admin, "waiting", nil)
	// The stream picks at random between its end and the next event, so one
	// round could pass by luck.
	for i := range 10 {
		w := &blockedWriter{header: http.Header{}, blocked: make(chan struct{}), release: make(chan struct{})}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second) // only bounds a test that fails
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/events", nil)
		req.Header.Set(APIKeyHeader, c.newAPIKey("read"))
		before := h.hub.Subscribers()
		done := make(chan struct{})
		go func() {
			defer close(done)
			h.srv.Config.Handler.ServeHTTP(w, req)
		}()
		for h.hub.Subscribers() == before && ctx.Err() == nil {
			time.Sleep(time.Millisecond)
		}
		// A second stream of the account shows when the change was seen.
		probe := c.openStream()
		for range 5 {
			h.hub.Publish("wait", nil, events.Audience{Users: []uuid.UUID{u.Id}})
		}
		<-w.blocked
		role := []string{"admin", "user"}[i%2]
		call[apigen.User](admin, http.MethodPatch, "/api/v1/users/"+u.Id.String(), map[string]any{"role": role}, http.StatusOK)
		// The rights are read together: after probes opened and ended since, the
		// look that ended this one is over.
		probe.ends()
		h.stays(admin)
		close(w.release)
		<-done
		cancel()
		if w.waitCount != 1 {
			t.Fatalf("round %d: %d events written after the stream had to end, want only the first", i, w.waitCount)
		}
	}
}
