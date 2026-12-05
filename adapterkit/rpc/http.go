package rpc

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/jgchn/jingles/adapterkit/adapter"
)

// Error is how either end answers a failed call: {"error": {...}}. AlertKind
// rebuilds an *adapter.Alert, Code one of the sentinel errors below or of
// package adapter, and Errors the parts of a joined error, each alerted on its
// own as the core alerts them.
type Error struct {
	Message   string   `json:"message"`
	AlertKind string   `json:"alert_kind,omitempty"`
	Code      string   `json:"code,omitempty"`
	Errors    []*Error `json:"errors,omitempty"`
}

// ErrorBody is the body of a failed call.
type ErrorBody struct {
	Error *Error `json:"error"`
}

// Errors either end tells apart by Error.Code.
var (
	// ErrDown means the other end could not be reached, or answered as no
	// jingles server does: the adapter (or the controller) is down.
	ErrDown = errors.New("not reachable")
	// ErrNotOpen is an adapter's answer, with 409, to a call on a connection
	// it does not have open (it restarted); the client opens it again.
	ErrNotOpen        = errors.New("connection not open")
	ErrUnauthorized   = errors.New("bad or missing token")
	ErrBadRequest     = errors.New("bad request")
	ErrNotImplemented = errors.New("not implemented")
)

var codes = map[string]error{
	"not_found":       adapter.ErrNotFound,
	"conflict":        adapter.ErrConflict,
	"not_open":        ErrNotOpen,
	"unauthorized":    ErrUnauthorized,
	"bad_request":     ErrBadRequest,
	"not_implemented": ErrNotImplemented,
}

// ErrorOf is err as the wire carries it; nil is nil.
func ErrorOf(err error) *Error {
	if err == nil {
		return nil
	}
	e := &Error{Message: err.Error()}
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		for _, part := range j.Unwrap() {
			e.Errors = append(e.Errors, ErrorOf(part))
		}
		return e
	}
	var a *adapter.Alert
	if errors.As(err, &a) {
		e.AlertKind = a.Kind
	}
	for code, target := range codes {
		if errors.Is(err, target) {
			e.Code = code
		}
	}
	return e
}

// Err rebuilds the error e carries; nil is nil.
func (e *Error) Err() error {
	if e == nil {
		return nil
	}
	if len(e.Errors) > 0 {
		errs := make([]error, len(e.Errors))
		for i, part := range e.Errors {
			errs[i] = part.Err()
		}
		return errors.Join(errs...)
	}
	var err error = &coded{msg: e.Message, code: codes[e.Code]}
	if e.AlertKind != "" {
		err = &adapter.Alert{Kind: e.AlertKind, Err: err}
	}
	return err
}

// coded is an error from the other end: its message, and the sentinel its code
// names, if any.
type coded struct {
	msg  string
	code error
}

func (c *coded) Error() string { return c.msg }
func (c *coded) Unwrap() error { return c.code }

// Status is the HTTP status a failed call is answered with.
func Status(err error) int {
	switch {
	case errors.Is(err, ErrNotOpen):
		return http.StatusConflict
	case errors.Is(err, ErrUnauthorized):
		return http.StatusUnauthorized
	case errors.Is(err, ErrBadRequest):
		return http.StatusBadRequest
	case errors.Is(err, adapter.ErrNotFound), errors.Is(err, ErrNotImplemented):
		return http.StatusNotFound
	case errors.Is(err, adapter.ErrConflict):
		return http.StatusPreconditionFailed
	}
	return http.StatusInternalServerError
}

// WriteJSON answers with v as JSON.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// WriteError answers with err in the error shape.
func WriteError(w http.ResponseWriter, err error) {
	WriteJSON(w, Status(err), ErrorBody{Error: ErrorOf(err)})
}

// Authorized reports whether r carries token as its bearer token; an empty
// token authorizes nothing.
func Authorized(r *http.Request, token string) bool {
	got := Bearer(r)
	return token != "" && subtle.ConstantTimeCompare([]byte(got), []byte(token)) == 1
}

// Bearer is r's bearer token, "" when it has none.
func Bearer(r *http.Request) string {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return ""
	}
	return tok
}

// maxBody bounds a request or response body (an API call's body, a page of
// audit) so a bad peer cannot exhaust memory.
const maxBody = 64 << 20

// Handler serves one endpoint: it decodes the request body into Req (none for
// a GET) and answers with what f returns, or its error in the error shape.
func Handler[Req, Resp any](f func(r *http.Request, req *Req) (Resp, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req Req
		if r.Method != http.MethodGet {
			if err := json.NewDecoder(io.LimitReader(r.Body, maxBody)).Decode(&req); err != nil {
				WriteError(w, fmt.Errorf("%w: %v", ErrBadRequest, err))
				return
			}
		}
		resp, err := f(r, &req)
		if err != nil {
			WriteError(w, err)
			return
		}
		WriteJSON(w, http.StatusOK, resp)
	}
}

// Caller calls one end's endpoints with its bearer token.
type Caller struct {
	URL   string // the base URL, such as http://jingles-adapter-github:8090
	Token string
	HTTP  *http.Client // nil means http.DefaultClient
}

// Call POSTs in (GETs when in is nil) to path and decodes the answer into out
// (unless nil). A failed call's error is rebuilt from the error shape; a peer
// that cannot be reached, or answers without it, is ErrDown.
func (c Caller) Call(ctx context.Context, path string, header http.Header, in, out any) error {
	method, body := http.MethodGet, io.Reader(nil)
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		method, body = http.MethodPost, bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(c.URL, "/")+path, body)
	if err != nil {
		return err
	}
	for k, v := range header {
		req.Header[k] = v
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w: %v", ErrDown, err)
	}
	defer resp.Body.Close()
	dec := json.NewDecoder(io.LimitReader(resp.Body, maxBody))
	if resp.StatusCode == http.StatusOK {
		if out == nil {
			return nil
		}
		if err := dec.Decode(out); err != nil {
			return fmt.Errorf("%w: reading %s: %v", ErrDown, path, err)
		}
		return nil
	}
	var eb ErrorBody
	if err := dec.Decode(&eb); err != nil || eb.Error == nil {
		return fmt.Errorf("%w: %s answered HTTP %d", ErrDown, path, resp.StatusCode)
	}
	return eb.Error.Err()
}
