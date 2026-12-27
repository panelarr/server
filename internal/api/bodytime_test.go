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
					expectSlowProblem(t, res, body, http.StatusRequestTimeout, CodeBodyTimeout)
				}
				if took > 10*time.Second {
					t.Errorf("%s: answered after %s", tc.name, took)
				}
			}
			res, body, _ := h.sendSlowly(http.MethodPost, "/api/v1/me/imports/lists", withKey("application/json"), 100_000, "{", gap)
			expectSlowProblem(t, res, body, http.StatusRequestTimeout, CodeBodyTimeout)

			res, body, _ = h.sendSlowly(http.MethodGet, "/api/v1/events", withKey("application/json"), 100_000, "{", gap)
			expectSlowProblem(t, res, body, http.StatusRequestTimeout, CodeBodyTimeout)

			res, body, _ = h.sendSlowly(http.MethodPost, "/mcp", withKey("application/json"), 100_000, "{", gap)
			if res != http.StatusRequestTimeout || !strings.Contains(string(body), "too slowly") {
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

func TestSlowSteadyUploadWorks(t *testing.T) {
	t.Parallel()
	h := newHarness(t, withBodyTimes(testBodyTimes))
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

	// Well over the grace and the idle time in total, at about twice the
	// least rate.
	slow := &steady{data: form.Bytes(), piece: 200, pause: 100 * time.Millisecond}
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
	if took := time.Since(start); took < 2*testBodyTimes.Grace {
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
