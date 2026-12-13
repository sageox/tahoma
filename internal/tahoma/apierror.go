package tahoma

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"

	"github.com/sageox/tahoma/internal/sandbox"
	"github.com/sageox/tahoma/internal/sandbox/kube"
)

// userError is an error Tahoma wrote for the person who asked, as a reason they can act
// on: the API shows its text, with code as the status. Any other error is internal.
type userError struct {
	code int
	err  error
}

func (e *userError) Error() string { return e.err.Error() }
func (e *userError) Unwrap() error { return e.err }

// forUser marks err, a reason written for people, as a 400 refusal.
func forUser(err error) error {
	if err == nil {
		return nil
	}
	return &userError{http.StatusBadRequest, err}
}

func forUserf(format string, a ...any) error { return forUser(fmt.Errorf(format, a...)) }

// publicMessage returns the client-safe text when err carries an intentional public
// refusal or sql.ErrNoRows; internal errors return ("", false).
func publicMessage(err error) (string, bool) {
	var rf *userError
	if errors.As(err, &rf) {
		return rf.Error(), true
	}
	if errors.Is(err, sql.ErrNoRows) {
		return "not found", true
	}
	return "", false
}

// sanitizedHost extracts host[:port] from raw without userinfo, path, or query.
func sanitizedHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Host
}

// sanitizeErrorText masks token-shaped secrets and truncates URLs to scheme://host/….
func sanitizeErrorText(s string) string {
	masked, _ := newScanner(nil).maskText(s)
	return urlInText.ReplaceAllString(masked, "$1$2/…")
}

type upstreamHTTPError struct {
	op     string
	host   string
	status int
	err    error
}

func (e *upstreamHTTPError) Error() string {
	if e.host != "" && e.status > 0 {
		return fmt.Sprintf("%s %s: %d %s", e.op, e.host, e.status, http.StatusText(e.status))
	}
	if e.host != "" {
		return fmt.Sprintf("%s %s", e.op, e.host)
	}
	return e.op
}

func (e *upstreamHTTPError) Unwrap() error { return e.err }

// logErrorAttrs extracts allowlisted structured fields for logging so raw upstream
// response bodies and URLs (which can hold credentials or query tokens) are never logged.
func logErrorAttrs(err error) []any {
	return logErrorAttrsWith(err, sanitizeErrorText)
}

func (s *Server) logErrorAttrsFor(coworker string, err error) []any {
	scrub := sanitizeErrorText
	if s != nil && s.S != nil && coworker != "" {
		scrub = func(text string) string {
			return s.forLog(coworker, sanitizeErrorText(text))
		}
	}
	return logErrorAttrsWith(err, scrub)
}

func logErrorAttrsWith(err error, scrub func(string) string) []any {
	if err == nil {
		return nil
	}
	var up *sandbox.UpstreamError
	if errors.As(err, &up) {
		return []any{"op", up.Provider + " " + up.Method, "host", up.Host, "status", up.Status}
	}
	var ke *kube.APIError
	if errors.As(err, &ke) {
		return []any{"op", "nitro " + ke.Method, "status", ke.Code}
	}
	var rm *resourceMismatchError
	if errors.As(err, &rm) {
		return []any{"op", "oauth_resource_mismatch", "coworker", rm.coworker, "connection", rm.conn, "grant_host", rm.wantHost, "target_host", rm.gotHost}
	}
	var he *upstreamHTTPError
	if errors.As(err, &he) {
		return []any{"op", he.op, "host", he.host, "status", he.status}
	}
	var sa *slackAnswer
	if errors.As(err, &sa) {
		return []any{"op", "slack " + sa.method, "code", sa.code}
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		inner := ""
		if ue.Err != nil {
			inner = scrub(ue.Err.Error())
		}
		return []any{"op", ue.Op, "host", sanitizedHost(ue.URL), "err", inner}
	}
	return []any{"err", scrub(err.Error())}
}

func (s *Server) logInternalError(msg string, err error, attrs ...any) string {
	return s.logInternalErrorFor("", msg, err, attrs...)
}

func (s *Server) logger() *slog.Logger {
	if s != nil && s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

func (s *Server) logInternalErrorFor(coworker, msg string, err error, attrs ...any) string {
	id := logID()[:16]
	all := make([]any, 0, len(attrs)+8)
	all = append(all, "request_id", id)
	all = append(all, attrs...)
	all = append(all, s.logErrorAttrsFor(coworker, err)...)
	s.logger().Error(msg, all...)
	return id
}

// apiError answers an API request that failed. A refusal is shown as written and a
// missing row as 404; anything else is logged with a request id, and the client gets
// only that id.
func (s *Server) apiError(w http.ResponseWriter, r *http.Request, err error) {
	var rf *userError
	switch {
	case errors.As(err, &rf):
		fail(w, rf.code, rf.Error())
	case errors.Is(err, sql.ErrNoRows):
		fail(w, http.StatusNotFound, "not found")
	default:
		id := s.logInternalError("api request failed", err, "method", r.Method, "route", r.Pattern)
		w.Header().Set("X-Request-Id", id)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": "internal error", "request_id": id})
	}
}

func noCoworker(id string) error {
	return &userError{http.StatusNotFound, fmt.Errorf("no coworker %q", id)}
}

func isNotFound(err error) bool {
	var ue *userError
	return errors.Is(err, ErrNotFound) || (errors.As(err, &ue) && ue.code == http.StatusNotFound)
}

// coworkerErr is a lookup's error: a missing coworker is a refusal, any other failure is
// the store's.
func coworkerErr(id string, err error) error {
	if errors.Is(err, ErrNotFound) {
		return noCoworker(id)
	}
	return err
}

// hideError answers a request the handler can't name the cause of to its client, a
// machine's or a page's, with code and msg, and logs the cause.
func (s *Server) hideError(w http.ResponseWriter, r *http.Request, code int, msg string, err error) {
	all := []any{"method", r.Method, "route", r.Pattern, "status", code}
	all = append(all, logErrorAttrs(err)...)
	s.Log.Error("request failed", all...)
	http.Error(w, msg, code)
}
