// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"sync/atomic"
	"time"
)

// Request bodies are read under a time limit that follows their progress,
// not one total: a large upload over a slow line takes as long as it needs,
// while a body that stops or barely moves is given up. Only reading a body
// is limited. Requests without one (event streams, downloads, images) get
// no deadline at all, and responses are never timed.

// BodyTimes are the time limits for receiving a request body; a field
// left zero takes its default.
type BodyTimes struct {
	// Idle is the longest wait for the next bytes.
	Idle time.Duration
	// Grace and MinRate (bytes a second) bound the whole body: the time
	// spent waiting for it may not pass Grace plus what has arrived at
	// MinRate.
	Grace   time.Duration
	MinRate int
}

// The defaults: 4 KiB/s is far below any line that can carry an upload, and
// still bounds the largest one (64 MiB) to some hours.
const (
	defaultBodyIdle    = 30 * time.Second
	defaultBodyGrace   = 30 * time.Second
	defaultBodyMinRate = 4 << 10
)

// refusedDrain is how long an answered request's unread body is still
// taken in before the connection is closed.
const refusedDrain = 2 * time.Second

// CodeBodyTimeout answers a request whose body came too slowly.
const CodeBodyTimeout = "body_timeout"

// bodyTimeoutStatus goes with it. Not 408, though that is its name: a
// browser resends a request answered 408 on a reused connection by itself,
// so the person on a stalled line would wait through the limit twice.
const bodyTimeoutStatus = http.StatusBadRequest

const bodyTimeoutDetail = "the request body arrived too slowly; send it again"

func (t BodyTimes) withDefaults() BodyTimes {
	if t.Idle <= 0 {
		t.Idle = defaultBodyIdle
	}
	if t.Grace <= 0 {
		t.Grace = defaultBodyGrace
	}
	if t.MinRate <= 0 {
		t.MinRate = defaultBodyMinRate
	}
	return t
}

// timedBody is a request body read under BodyTimes.
type timedBody struct {
	io.ReadCloser
	rc    *http.ResponseController
	times BodyTimes
	// waited is the time spent in Read so far: the server's own work
	// between reads doesn't count against the client.
	waited   time.Duration
	received int64
	// done: read to its end. No deadline is set after that, as the server
	// then waits on the connection to notice a client that goes away.
	done     atomic.Bool
	timedOut atomic.Bool
}

func (b *timedBody) Read(p []byte) (int, error) {
	if b.done.Load() {
		return b.ReadCloser.Read(p)
	}
	allowed := b.times.Grace + time.Duration(float64(b.received)/float64(b.times.MinRate)*float64(time.Second))
	start := time.Now()
	// Fails only for a writer without a connection, checked before.
	_ = b.rc.SetReadDeadline(start.Add(min(b.times.Idle, allowed-b.waited)))
	n, err := b.ReadCloser.Read(p)
	b.waited += time.Since(start)
	b.received += int64(n)
	switch {
	case errors.Is(err, io.EOF):
		b.done.Store(true)
	case errors.Is(err, os.ErrDeadlineExceeded):
		b.timedOut.Store(true)
	}
	return n, err
}

type timedBodyKey struct{}

// limitBodyTime puts request bodies under the time limits.
func limitBodyTime(times BodyTimes) func(http.Handler) http.Handler {
	times = times.withDefaults()
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Body == nil || r.Body == http.NoBody {
				next.ServeHTTP(w, r)
				return
			}
			rc := http.NewResponseController(w)
			// Also covers a body no handler reads, which the server takes
			// in itself before it answers.
			if rc.SetReadDeadline(time.Now().Add(times.Grace)) != nil {
				// No connection behind it: a call made inside the server.
				next.ServeHTTP(w, r)
				return
			}
			b := &timedBody{ReadCloser: r.Body, rc: rc, times: times}
			r = r.WithContext(context.WithValue(r.Context(), timedBodyKey{}, b))
			r.Body = b
			next.ServeHTTP(w, r)
		})
	}
}

// bodyProblem adjusts an error answer p to the state of the request's body.
// A body that timed out is the reason, whatever failed because of it. One
// that isn't read to its end is not waited for: the answer goes out now and
// the connection is closed.
func bodyProblem(w http.ResponseWriter, r *http.Request, p *Problem) *Problem {
	b, _ := r.Context().Value(timedBodyKey{}).(*timedBody)
	if b == nil || b.done.Load() {
		return p
	}
	w.Header().Set("Connection", "close")
	if b.timedOut.Load() {
		return NewProblem(bodyTimeoutStatus, CodeBodyTimeout, bodyTimeoutDetail)
	}
	_ = b.rc.SetReadDeadline(time.Now().Add(refusedDrain))
	return p
}
