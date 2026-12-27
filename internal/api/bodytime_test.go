// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	"github.com/panelarr/server/internal/api/apigen"
	"github.com/panelarr/server/internal/events"
)

// testBodyTimes are short limits, so tests don't take the real ones.
var testBodyTimes = BodyTimes{Idle: 400 * time.Millisecond, Grace: time.Second, MinRate: 1000}

func withBodyTimes(t BodyTimes) harnessOpt {
	return func(d *Deps) { d.Bodies = t }
}

// sendSlowly sends a request that declares length bytes of body, sends
// first and then one byte of rest every gap, and returns the answer.
func (h *harness) sendSlowly(method, path string, header http.Header, length int, first string, gap time.Duration) (int, []byte, time.Duration) {
	t := h.t
	t.Helper()
	conn, err := net.Dial("tcp", h.srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close() //nolint:errcheck // a test's connection
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
	var head strings.Builder
	fmt.Fprintf(&head, "%s %s HTTP/1.1\r\nHost: example.com\r\nContent-Length: %d\r\n", method, path, length)
	for k, v := range header {
		fmt.Fprintf(&head, "%s: %s\r\n", k, v[0])
	}
	head.WriteString("\r\n" + first)
	start := time.Now()
	if _, err := io.WriteString(conn, head.String()); err != nil {
		t.Fatal(err)
	}
	stop, stopped := make(chan struct{}), make(chan struct{})
	defer func() { close(stop); <-stopped }()
	go func() {
		defer close(stopped)
		if gap <= 0 {
			return // nothing more comes
		}
		for {
			select {
			case <-stop:
				return
			case <-time.After(gap):
			}
			if _, err := io.WriteString(conn, " "); err != nil {
				return
			}
		}
	}()
	br := bufio.NewReader(conn)
	res, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("%s %s: no answer: %v", method, path, err)
	}
	body, err := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if err != nil {
		t.Fatalf("%s %s: answer cut off: %v", method, path, err)
	}
	took := time.Since(start)
	// The connection doesn't stay open for the rest of the body.
	if _, err := br.ReadByte(); err == nil {
		t.Fatalf("%s %s: more after the answer", method, path)
	} else if ne := net.Error(nil); errors.As(err, &ne) && ne.Timeout() {
		t.Fatalf("%s %s: the connection stayed open", method, path)
	}
	return res.StatusCode, body, took
}

func expectSlowProblem(t *testing.T, got int, body []byte, status int, code string) {
	t.Helper()
	var p apigen.Problem
	if got != status || json.Unmarshal(body, &p) != nil || p.Code != code {
		t.Fatalf("got %d %s, want %d %s", got, body, status, code)
	}
}

func TestSlowBodyIsCutOff(t *testing.T) {
	t.Parallel()
	h := newHarness(t, withMCP(), withBodyTimes(testBodyTimes))
	admin, _ := h.setupAdmin()
	key := admin.newAPIKey("read", "write", "admin")
	withKey := func(contentType string) http.Header {
		return http.Header{"Content-Type": {contentType}, "Authorization": {"Bearer " + key}}
	}
	anonymous := http.Header{"Content-Type": {"application/json"}}
	const multi = "multipart/form-data; boundary=x"
	part := "--x\r\nContent-Disposition: form-data; name=\"file\"; filename=\"a.tachibk\"\r\n\r\nabc"

	// gap 0: the body stops. Else it trickles, each byte well within the
	// idle limit.
	for name, gap := range map[string]time.Duration{"stalls": 0, "trickles": 100 * time.Millisecond} {
		t.Run(name, func(t *testing.T) {
			for _, tc := range []struct {
				name, path, first string
				header            http.Header
			}{
				{"JSON route with a key", "/api/v1/me/api-keys", "{", withKey("application/json")},
				{"JSON route without a key", "/api/v1/auth/login", "{", anonymous},
				{"backup upload", "/api/v1/me/imports", part, withKey(multi)},
				{"list upload", "/api/v1/me/imports/lists/upload", part, withKey(multi)},
			} {
				res, body, took := h.sendSlowly(http.MethodPost, tc.path, tc.header, 100_000, tc.first, gap)
				if tc.path == "/api/v1/me/api-keys" {
					// A session-only route: refused before its body.
					expectSlowProblem(t, res, body, http.StatusForbidden, "session_required")
				} else {
					expectSlowProblem(t, res, body, http.StatusBadRequest, CodeBodyTimeout)
				}
				if took > 10*time.Second {
					t.Errorf("%s: answered after %s", tc.name, took)
				}
			}
			res, body, _ := h.sendSlowly(http.MethodPost, "/api/v1/me/imports/lists", withKey("application/json"), 100_000, "{", gap)
			expectSlowProblem(t, res, body, http.StatusBadRequest, CodeBodyTimeout)

			res, body, _ = h.sendSlowly(http.MethodGet, "/api/v1/events", withKey("application/json"), 100_000, "{", gap)
			expectSlowProblem(t, res, body, http.StatusBadRequest, CodeBodyTimeout)

			res, body, _ = h.sendSlowly(http.MethodPost, "/mcp", withKey("application/json"), 100_000, "{", gap)
			if res != http.StatusBadRequest || !strings.Contains(string(body), "too slowly") {
				t.Errorf("mcp: %d %s", res, body)
			}
		})
	}
}

// Who isn't allowed is told so at once, not after the limit.
func TestRefusedBeforeItsBody(t *testing.T) {
	t.Parallel()
	h := newHarness(t, withMCP(), withBodyTimes(BodyTimes{Idle: time.Minute, Grace: time.Minute, MinRate: 1}))
	h.setupAdmin()
	for _, path := range []string{"/api/v1/me/imports", "/api/v1/users", "/mcp", "/api/v1/setup/nothing"} {
		res, body, took := h.sendSlowly(http.MethodPost, path, http.Header{"Content-Type": {"application/json"}}, 100_000, "{", 0)
		want := http.StatusUnauthorized
		if path == "/api/v1/setup/nothing" {
			want = http.StatusNotFound
		}
		if res != want {
			t.Errorf("%s: %d %s, want %d", path, res, body, want)
		}
		if took > 10*time.Second {
			t.Errorf("%s: answered after %s", path, took)
		}
	}
}

// steady reads data a piece at a time with a pause before each.
type steady struct {
	data  []byte
	piece int
	pause time.Duration
}

func (s *steady) Read(p []byte) (int, error) {
	if len(s.data) == 0 {
		return 0, io.EOF
	}
	time.Sleep(s.pause)
	n := copy(p[:min(len(p), s.piece)], s.data)
	s.data = s.data[n:]
	return n, nil
}

// pipeListener hands the server connections made in memory.
type pipeListener struct {
	conns  chan net.Conn
	closed chan struct{}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error { close(l.closed); return nil }

func (l *pipeListener) Addr() net.Addr { return &net.TCPAddr{} }

// postOnFakeClock posts a body to handler behind testBodyTimes, piece by
// piece with a pause before each, and returns the answer's status and body.
// It must run in a synctest bubble: the clock then moves only when everything
// waits, so the timing is exact however busy the machine is.
func postOnFakeClock(t *testing.T, handler http.HandlerFunc, pieces, piece int, pause time.Duration) (int, string) {
	t.Helper()
	l := &pipeListener{conns: make(chan net.Conn), closed: make(chan struct{})}
	srv := &http.Server{Handler: limitBodyTime(testBodyTimes)(handler), ReadHeaderTimeout: time.Minute}
	go func() { _ = srv.Serve(l) }()
	defer srv.Close() //nolint:errcheck // a test's server
	conn, server := net.Pipe()
	defer conn.Close() //nolint:errcheck // a test's connection
	l.conns <- server
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		if _, err := fmt.Fprintf(conn, "POST / HTTP/1.1\r\nHost: example.com\r\nContent-Length: %d\r\n\r\n", pieces*piece); err != nil {
			return
		}
		for range pieces {
			time.Sleep(pause)
			if _, err := io.WriteString(conn, strings.Repeat("x", piece)); err != nil {
				return
			}
		}
	}()
	res, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close() //nolint:errcheck // a test's answer
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	<-sent
	return res.StatusCode, string(body)
}

// A body that keeps coming above the least rate is read to its end, though
// it takes well over the grace and the idle time in total.
func TestSlowSteadyBodyIsRead(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		// 30 pieces of 200 bytes, 100 ms apart: twice the least rate.
		status, body := postOnFakeClock(t, func(w http.ResponseWriter, r *http.Request) {
			n, err := io.Copy(io.Discard, r.Body)
			fmt.Fprint(w, n, err)
		}, 30, 200, 100*time.Millisecond)
		if status != http.StatusOK || body != "6000 <nil>" {
			t.Fatalf("got %d %s", status, body)
		}
		if took := time.Since(start); took != 3*time.Second {
			t.Fatalf("took %s", took)
		}
	})
}

// The limits end with the body: the handler may work on for as long as it
// needs, and its request isn't cancelled.
func TestHandlerOutlivesBodyLimits(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		status, body := postOnFakeClock(t, func(w http.ResponseWriter, r *http.Request) {
			_, err := io.ReadAll(r.Body)
			// Reading on at the end, as a decoder may, sets no new limit.
			_, again := r.Body.Read(make([]byte, 1))
			select {
			case <-r.Context().Done():
			case <-time.After(5 * testBodyTimes.Grace):
			}
			fmt.Fprint(w, err, " ", again, " ", r.Context().Err())
		}, 2, 100, 100*time.Millisecond)
		if status != http.StatusOK || body != "<nil> EOF <nil>" {
			t.Fatalf("got %d %s", status, body)
		}
	})
}

// The same through the whole server, to an upload route. The limits leave
// room for a busy machine; TestSlowSteadyBodyIsRead holds the exact ones.
func TestSlowSteadyUploadWorks(t *testing.T) {
	t.Parallel()
	limits := BodyTimes{Idle: 20 * time.Second, Grace: 5 * time.Second, MinRate: 20}
	h := newHarness(t, withBodyTimes(limits))
	admin, _ := h.setupAdmin()
	var list bytes.Buffer
	list.WriteString(`{"name":"slow","items":[{"ref":"1","title":"One"}]}`)
	list.WriteString(strings.Repeat(" ", 6000))
	var form bytes.Buffer
	mw := multipart.NewWriter(&form)
	part, err := mw.CreateFormFile("file", "list.json")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = part.Write(list.Bytes())
	_ = mw.Close()

	// Longer than the grace in total: only what has arrived buys the time.
	slow := &steady{data: form.Bytes(), piece: 200, pause: 200 * time.Millisecond}
	start := time.Now()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, h.srv.URL+listsPath+"/upload", slow)
	if err != nil {
		t.Fatal(err)
	}
	req.ContentLength = int64(form.Len())
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set(CSRFHeader, admin.csrf)
	got, err := admin.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer got.Body.Close() //nolint:errcheck // a test's answer
	body, _ := io.ReadAll(got.Body)
	if got.StatusCode != http.StatusAccepted {
		t.Fatalf("upload: %d %s", got.StatusCode, body)
	}
	if took := time.Since(start); took <= limits.Grace {
		t.Fatalf("the upload took only %s: not slow enough to prove anything", took)
	}
}

// The limits are on bodies only: a stream outlives them.
func TestEventStreamOutlivesBodyLimits(t *testing.T) {
	t.Parallel()
	h := newHarness(t, withBodyTimes(testBodyTimes))
	admin, user := h.setupAdmin()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, h.srv.URL+"/api/v1/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := admin.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close() //nolint:errcheck // a stream
	lines := bufio.NewScanner(res.Body)
	wait := func(want string) {
		t.Helper()
		for lines.Scan() {
			if lines.Text() == want {
				return
			}
		}
		t.Fatalf("the stream ended before %q: %v", want, lines.Err())
	}
	wait("event: ready")
	time.Sleep(2 * testBodyTimes.Grace)
	h.hub.Publish("test.event", map[string]string{}, events.Audience{Users: []uuid.UUID{user.Id}})
	wait("event: test.event")
}
