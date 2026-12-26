// SPDX-License-Identifier: GPL-3.0-or-later

package mcp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"runtime/debug"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/panelarr/server/internal/auth"
)

// toolTimeout bounds one tool call.
const toolTimeout = time.Minute

// Tool is one MCP tool: its name, the API key scope it needs, its input
// and output, and the REST operations it calls.
type Tool[In, Out any] struct {
	Name        string
	Title       string
	Description string
	// Scope is auth.ScopeRead for a tool that only reads, auth.ScopeWrite
	// for one that changes something. The API checks each operation the
	// tool calls again.
	Scope string
	// Input is the input's schema, with its limits. Nil: derived from In,
	// which has none.
	Input *jsonschema.Schema
	// Shown, when set, is the input schema tools/list shows instead of
	// Input: for a tool that checks parts of its input itself, so that one
	// wrong value doesn't refuse the whole call.
	Shown *jsonschema.Schema
	// Calls is how many API calls the input makes, counted against the
	// call rate before the tool runs. Nil: each call is counted as it is
	// made.
	Calls func(In) int
	Run   func(ctx context.Context, api *API, in In) (Out, error)
}

// session is one request's caller.
type session struct {
	server  *Server
	request *http.Request
	caller  *auth.Principal
	// importID is the import the call was about, for the audit line.
	importID string
	// shown are the input schemas tools/list shows in place of those the
	// input is checked against.
	shown map[string]*jsonschema.Schema
}

// importRef is an input or output that names an import.
type importRef interface{ importRef() string }

var errInternal = errors.New("internal error")

// rateLimited refuses a call over the call rate.
func rateLimited(wait int) error {
	return &APIError{Status: http.StatusTooManyRequests, Code: "rate_limited", Detail: fmt.Sprintf("too many calls: try again in %d seconds", wait)}
}

// Add registers a tool.
func Add[In, Out any](s *Server, t Tool[In, Out]) {
	s.names[t.Name] = true
	s.tools = append(s.tools, func(srv *sdk.Server, sess *session) {
		def := &sdk.Tool{
			Name: t.Name, Title: t.Title, Description: t.Description,
			Annotations: &sdk.ToolAnnotations{ReadOnlyHint: t.Scope == auth.ScopeRead},
		}
		if t.Input != nil {
			def.InputSchema = t.Input
		}
		if t.Shown != nil {
			sess.shown[t.Name] = t.Shown
		}
		sdk.AddTool(srv, def, func(ctx context.Context, _ *sdk.CallToolRequest, in In) (_ *sdk.CallToolResult, out Out, err error) {
			log := s.opts.Log
			// The SDK runs tools outside the HTTP server's goroutine: a
			// panic here would take the process down.
			defer func() {
				if v := recover(); v != nil {
					log.ErrorContext(ctx, "panic in an MCP tool", "panic", v, "tool", t.Name, "stack", string(debug.Stack()))
					err = errInternal
				}
			}()
			if !sess.caller.HasScope(t.Scope) {
				return nil, out, fmt.Errorf("%s needs an API key with the %s scope (insufficient_scope)", t.Name, t.Scope)
			}
			api := &API{handler: s.opts.API, base: s.opts.BasePath, from: sess.request, web: s.opts.PublicURL}
			take := func(calls int) error {
				if ok, wait := s.limits.take(sess.caller.User.ID, calls); !ok {
					return rateLimited(wait)
				}
				return nil
			}
			if t.Calls == nil {
				api.charge = func() error { return take(1) }
			} else if err := take(max(t.Calls(in), 1)); err != nil {
				return nil, out, err
			}
			// Both have passed their schema, so an ID is safe to log.
			if r, is := any(in).(importRef); is {
				sess.importID = r.importRef()
			}
			ctx, cancel := context.WithTimeout(ctx, toolTimeout)
			defer cancel()
			out, err = t.Run(ctx, api, in)
			var refused *APIError
			if err != nil && !errors.As(err, &refused) {
				log.ErrorContext(ctx, "mcp tool failed", "tool", t.Name, "err", err)
				err = errInternal
			}
			if r, is := any(out).(importRef); is && err == nil {
				sess.importID = r.importRef()
			}
			return nil, out, err
		})
	})
}

// showSchemas puts a tool's Shown schema into the list of tools.
func (sess *session) showSchemas(next sdk.MethodHandler) sdk.MethodHandler {
	return func(ctx context.Context, method string, req sdk.Request) (sdk.Result, error) {
		res, err := next(ctx, method, req)
		if list, is := res.(*sdk.ListToolsResult); is && err == nil {
			for i, tool := range list.Tools {
				if schema := sess.shown[tool.Name]; schema != nil {
					shown := *tool // the server's own stays as it is
					shown.InputSchema = schema
					list.Tools[i] = &shown
				}
			}
		}
		return res, err
	}
}

// audit logs every tool call: who called which tool, and whether it
// succeeded. It is a middleware so that it also sees the calls the SDK
// refuses before the tool runs, for their arguments or for an unknown name.
// Nothing the caller sent is logged: the name only if it is a tool's, and
// an import's ID only once its schema accepted it.
func (sess *session) audit(next sdk.MethodHandler) sdk.MethodHandler {
	return func(ctx context.Context, method string, req sdk.Request) (sdk.Result, error) {
		res, err := next(ctx, method, req)
		if method != "tools/call" {
			return res, err
		}
		tool, ok := "unknown", err == nil
		if p, is := req.GetParams().(*sdk.CallToolParamsRaw); is && sess.server.names[p.Name] {
			tool = p.Name
		}
		if r, is := res.(*sdk.CallToolResult); ok && is {
			ok = !r.IsError
		}
		if audited, is := sess.request.Context().Value(auditedKey{}).(*bool); is {
			*audited = true
		}
		sess.server.auditCall(sess.request, tool, ok, sess.importID)
		return res, err
	}
}

// auditCall writes the audit line of one tool call.
func (s *Server) auditCall(r *http.Request, tool string, ok bool, importID string) {
	caller := auth.FromContext(r.Context())
	// The request ID is the API's own: mcpCaller sets the header to the ID
	// the server gave the request, or took from the client, so it is also
	// the one in the request log of the API calls the tool made.
	attrs := []any{"component", "audit", "tool", tool, "actor", caller.User.ID,
		"api_key", caller.APIKeyID, "ok", ok, "request_id", r.Header.Get("X-Request-Id")}
	if importID != "" {
		attrs = append(attrs, "import", importID)
	}
	s.opts.Log.InfoContext(r.Context(), "mcp tool call", attrs...)
}

// onlyServed refuses the methods this server doesn't serve.
func onlyServed(next sdk.MethodHandler) sdk.MethodHandler {
	return func(ctx context.Context, method string, req sdk.Request) (sdk.Result, error) {
		if !methods[method] {
			return nil, &jsonrpc.Error{Code: jsonrpc.CodeMethodNotFound, Message: "method not found"}
		}
		return next(ctx, method, req)
	}
}
