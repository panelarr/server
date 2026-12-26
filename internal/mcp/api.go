// SPDX-License-Identifier: GPL-3.0-or-later

package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// maxResponseBytes caps one answer of the API.
const maxResponseBytes = 8 << 20

// forwarded are the headers of the MCP request that go with each API call:
// the key, in either header the API takes it in, and what the API logs or
// reads about a client. Cookies are not among them.
var forwarded = []string{"Authorization", "X-Api-Key", "User-Agent", "Accept-Language", "X-Forwarded-For", "X-Request-Id"}

// API calls the REST API as the MCP request's caller, in the process: the
// request goes through the same middleware and handlers as one from the
// network.
type API struct {
	handler http.Handler
	base    string
	from    *http.Request
	// web is the public URL of the web app, or "".
	web string
	// charge, when set, counts each call against the caller's rate before
	// it is made.
	charge func() error
}

// viaAssistant marks the context of the API calls tools make. Only this
// package can set it, so no request from the network carries it.
type viaAssistant struct{}

// FromAssistant reports whether a request to the API is a tool's.
func FromAssistant(ctx context.Context) bool {
	v, _ := ctx.Value(viaAssistant{}).(bool)
	return v
}

// APIError is an operation the API refused or failed.
type APIError struct {
	Status int
	Code   string
	Detail string
}

func (e *APIError) Error() string {
	detail := e.Detail
	if detail == "" {
		detail = http.StatusText(e.Status)
	}
	return fmt.Sprintf("%s (%s)", detail, e.Code)
}

// Do calls an operation. path is below the API's base path, with its
// parameters escaped; a non-nil in is sent as JSON, and a successful answer
// is decoded into a non-nil out.
func (a *API) Do(ctx context.Context, method, path string, query url.Values, in, out any) error {
	if a.charge != nil {
		if err := a.charge(); err != nil {
			return err
		}
	}
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	// A context of its own: the API's router would take the MCP request's
	// values (its route, its caller) for this one's. Only cancellation
	// carries over.
	inner, cancel := context.WithCancel(context.WithValue(context.Background(), viaAssistant{}, true))
	defer cancel()
	stop := context.AfterFunc(ctx, cancel)
	defer stop()
	target := a.base + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(inner, method, target, body) //nolint:contextcheck // see above
	if err != nil {
		return err
	}
	req.Host, req.RemoteAddr = a.from.Host, a.from.RemoteAddr
	for _, name := range forwarded {
		if v := a.from.Header.Values(name); len(v) > 0 {
			req.Header[http.CanonicalHeaderKey(name)] = v
		}
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res := &recorder{header: http.Header{}}
	a.handler.ServeHTTP(res, req)
	if ctx.Err() != nil {
		return &APIError{Status: http.StatusGatewayTimeout, Code: "timeout", Detail: "the call took too long"}
	}
	if res.tooLarge {
		return errors.New("mcp: the API's answer is too large")
	}
	if res.status >= http.StatusMultipleChoices {
		var p struct {
			Code   string `json:"code"`
			Detail string `json:"detail"`
			Errors []struct {
				Field   string `json:"field"`
				Message string `json:"message"`
			} `json:"errors"`
		}
		_ = json.Unmarshal(res.body.Bytes(), &p)
		detail := p.Detail
		for _, f := range p.Errors {
			detail += "; " + f.Field + ": " + f.Message
		}
		return &APIError{Status: res.status, Code: clean(p.Code, maxName), Detail: clean(strings.TrimPrefix(detail, "; "), maxMessage)}
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(res.body.Bytes(), out)
}

// Get reads an operation's answer into out.
func (a *API) Get(ctx context.Context, path string, query url.Values, out any) error {
	return a.Do(ctx, http.MethodGet, path, query, nil, out)
}

// recorder keeps an answer in memory.
type recorder struct {
	header   http.Header
	status   int
	body     bytes.Buffer
	tooLarge bool
}

func (r *recorder) Header() http.Header { return r.header }

func (r *recorder) WriteHeader(status int) {
	if r.status == 0 {
		r.status = status
	}
}

func (r *recorder) Write(b []byte) (int, error) {
	r.WriteHeader(http.StatusOK)
	if r.body.Len()+len(b) > maxResponseBytes {
		r.tooLarge = true
		return 0, errors.New("mcp: answer too large")
	}
	return r.body.Write(b)
}
