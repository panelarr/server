// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/google/uuid"

	"github.com/panelarr/server/internal/api/apigen"
	"github.com/panelarr/server/internal/limits"
)

// Error codes shared by many endpoints. Feature code adds its own.
const (
	CodeInvalidRequest   = "invalid_request"
	CodeNotFound         = "not_found"
	CodeMethodNotAllowed = "method_not_allowed"
	CodeInternal         = "internal"
)

// Problem is an error a handler returns to send a specific problem
// response. Any other error becomes a 500 without details.
type Problem struct {
	Status int
	Code   string
	Detail string
	Fields []apigen.FieldError
	// CurrentRunID goes with already_running.
	CurrentRunID *uuid.UUID
	// CurrentRun is a plugin job's running run (its own ID).
	CurrentRun string
	// WorkID, WorkTitle and ChapterLabel say which chapter a reader
	// couldn't load (only when the caller may see it).
	WorkID       *uuid.UUID
	WorkTitle    string
	ChapterLabel string
	// theirs: the answer is another service's (a source, the metadata
	// service), so running the request again would only ask it again.
	theirs bool
}

func (p *Problem) Error() string { return p.Code + ": " + p.Detail }

// NewProblem builds a Problem.
func NewProblem(status int, code, detail string) *Problem {
	return &Problem{Status: status, Code: code, Detail: detail}
}

// theirs marks a problem as another service's answer.
func theirs(p *Problem) *Problem {
	p.theirs = true
	return p
}

// writeProblem writes p as application/problem+json.
func writeProblem(w http.ResponseWriter, r *http.Request, p *Problem) {
	p = bodyProblem(w, r, p)
	body := apigen.Problem{
		Type:     "about:blank",
		Title:    http.StatusText(p.Status),
		Status:   p.Status,
		Code:     p.Code,
		Instance: ptr(r.URL.Path),
	}
	if p.Detail != "" {
		body.Detail = ptr(p.Detail)
	}
	if id := RequestID(r.Context()); id != "" {
		body.RequestId = ptr(id)
	}
	if len(p.Fields) > 0 {
		body.Errors = &p.Fields
	}
	body.CurrentRunId = p.CurrentRunID
	body.CurrentRun = nonEmpty(p.CurrentRun)
	body.WorkId, body.WorkTitle, body.ChapterLabel = p.WorkID, nonEmpty(p.WorkTitle), nonEmpty(p.ChapterLabel)
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(p.Status)
	_ = json.NewEncoder(w).Encode(body)
}

// StatusClientClosedRequest answers a request whose client went away
// before it finished (as nginx's 499); the client never sees it, but the
// request log does.
const StatusClientClosedRequest = 499

// crowdedRetry is the Retry-After of a request refused because its sender has
// too many others going on, or the server is too busy with such requests.
const crowdedRetry = 2

// writeError turns any handler error into a problem response. Problems are
// sent as they are; anything else is logged and answered with a bare 500,
// so internal details never reach the client. A request whose client went
// away (a closed tab) isn't an error: 499, logged at debug level.
func writeError(log *slog.Logger) func(w http.ResponseWriter, r *http.Request, err error) {
	return func(w http.ResponseWriter, r *http.Request, err error) {
		if errors.Is(r.Context().Err(), context.Canceled) {
			log.DebugContext(r.Context(), "request canceled by the client", "err", err, "method", r.Method, "path", r.URL.Path, "request_id", RequestID(r.Context()))
			writeProblem(w, r, NewProblem(StatusClientClosedRequest, "client_closed_request", "the client went away"))
			return
		}
		var p *Problem
		if errors.As(err, &p) {
			writeProblem(w, r, p)
			return
		}
		if errors.Is(err, limits.ErrCrowded) {
			w.Header().Set("Retry-After", strconv.Itoa(crowdedRetry))
			writeProblem(w, r, NewProblem(http.StatusTooManyRequests, "busy", "too many of these requests at once; try again in a few seconds"))
			return
		}
		log.ErrorContext(r.Context(), "request failed", "err", err, "method", r.Method, "path", r.URL.Path, "request_id", RequestID(r.Context()))
		writeProblem(w, r, NewProblem(http.StatusInternalServerError, CodeInternal, ""))
	}
}

// The spec check knows a date-time only by its shape; this one refuses what
// can't be read as a time (30 February), naming the field.
func init() {
	openapi3.DefineStringFormatValidator("date-time", openapi3.NewCallbackValidator(func(s string) error {
		var t time.Time
		if t.UnmarshalText([]byte(s)) != nil {
			return errors.New("must be a date and time that exists, e.g. 2024-03-01T10:00:00Z")
		}
		return nil
	}))
}

// writeBadRequest answers requests the generated code couldn't decode
// (bad parameters or JSON). What passed the spec check is mostly a number
// the server's type can't hold, such as 2001.0 for a whole number.
func writeBadRequest(w http.ResponseWriter, r *http.Request, err error) {
	var te *json.UnmarshalTypeError
	if errors.As(err, &te) && r.GetBody != nil {
		if body, berr := r.GetBody(); berr == nil {
			defer body.Close() //nolint:errcheck // a buffer
			if field := fieldAt(body, te.Offset); field != "" {
				writeProblem(w, r, fieldProblem(field, "can't be "+te.Value+": must be "+typeName(te.Type)))
				return
			}
		}
	}
	writeProblem(w, r, NewProblem(http.StatusBadRequest, CodeInvalidRequest, err.Error()))
}

// typeName is a Go type for a caller.
func typeName(t reflect.Type) string {
	switch t.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return "a whole number without a decimal point"
	case reflect.Float32, reflect.Float64:
		return "a number"
	}
	return "a " + t.Kind().String()
}

// fieldAt returns the dotted path (as validationProblem names fields) of
// the value of a JSON body that ends at or after offset, or "".
func fieldAt(body io.Reader, offset int64) string {
	type level struct {
		key   string
		n     int
		array bool
		value bool // the next token of an object is a value
	}
	var stack []*level
	dec := json.NewDecoder(body)
	dec.UseNumber()
	for {
		t, err := dec.Token()
		if err != nil {
			return ""
		}
		var top *level
		if len(stack) > 0 {
			top = stack[len(stack)-1]
		}
		if d, ok := t.(json.Delim); ok && (d == '}' || d == ']') {
			stack = stack[:len(stack)-1]
			continue
		}
		if top != nil && !top.array && !top.value {
			top.key, _ = t.(string)
			top.value = true
			continue
		}
		if top != nil {
			if top.array {
				top.key = strconv.Itoa(top.n)
				top.n++
			}
			top.value = false
		}
		if d, ok := t.(json.Delim); ok {
			stack = append(stack, &level{array: d == '['})
			continue
		}
		if dec.InputOffset() >= offset {
			path := make([]string, len(stack))
			for i, l := range stack {
				path[i] = l.key
			}
			return strings.Join(path, ".")
		}
	}
}

func ptr[T any](v T) *T { return &v }

// validationProblem turns a spec validation failure into a 400 with one
// entry per failing field.
func validationProblem(err error) *Problem {
	var fields []apigen.FieldError
	var collect func(prefix string, err error)
	collect = func(prefix string, err error) {
		var multi openapi3.MultiError
		if errors.As(err, &multi) {
			for _, e := range multi {
				collect(prefix, e)
			}
			return
		}
		var re *openapi3filter.RequestError
		if errors.As(err, &re) {
			p := prefix
			if re.Parameter != nil {
				p = re.Parameter.Name
			}
			if re.Err != nil {
				collect(p, re.Err)
				return
			}
			fields = append(fields, apigen.FieldError{Field: p, Message: re.Reason})
			return
		}
		var se *openapi3.SchemaError
		if errors.As(err, &se) {
			field := strings.Join(se.JSONPointer(), ".")
			if prefix != "" && field != "" {
				field = prefix + "." + field
			} else if prefix != "" {
				field = prefix
			}
			fields = append(fields, apigen.FieldError{Field: field, Message: se.Reason})
			return
		}
		fields = append(fields, apigen.FieldError{Field: prefix, Message: err.Error()})
	}
	collect("", err)
	return &Problem{Status: http.StatusBadRequest, Code: CodeInvalidRequest, Detail: "the request doesn't match the API description", Fields: fields}
}

// fieldProblem is a 400 about one field.
func fieldProblem(field, message string) *Problem {
	return &Problem{Status: http.StatusBadRequest, Code: CodeInvalidRequest, Detail: message,
		Fields: []apigen.FieldError{{Field: field, Message: message}}}
}

// placedProblem is fieldProblem about one character of the field's text,
// counted from 1; 0 when it isn't known.
func placedProblem(field, message string, position int) *Problem {
	p := fieldProblem(field, message)
	p.Fields[0].Position = positionOf(position)
	return p
}

func positionOf(n int) *int {
	if n == 0 {
		return nil
	}
	return &n
}
