package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"go.temporal.io/sdk/temporal"
)

func hookActivities(t *testing.T, j Job, handler http.HandlerFunc) *activities {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return &activities{repo: j.Repo, base: j.Base, hookURL: srv.URL, hookKey: "fake", client: srv.Client()}
}

func TestHookRecovery(t *testing.T) {
	j := Job{Repo: "sample/project", Issue: 42, Base: "main"}
	var posts atomic.Int32
	var deleted atomic.Bool
	a := hookActivities(t, j, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fake" {
			t.Error("missing hook authorization")
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /executions/" + j.Key():
			if posts.Load() == 0 {
				w.WriteHeader(http.StatusNotFound)
				return
			}
		case "POST /":
			data, err := io.ReadAll(r.Body)
			const want = `{"repo":"sample/project","issue":42,"base":"main","branch":"tahoma/issue-42"}`
			if err != nil || string(data) != want || r.Header.Get("Idempotency-Key") != j.Key() ||
				r.Header.Get("Content-Type") != "application/json" {
				t.Error("incorrect hook submission")
			}
			if posts.Add(1) == 1 {
				// Simulate a turn accepted before the server failed to reply.
				w.WriteHeader(http.StatusBadGateway)
				return
			}
		case "DELETE /executions/" + j.Key():
			deleted.Store(true)
			w.WriteHeader(http.StatusNotFound)
			return
		default:
			t.Error("unexpected hook request")
		}
		fmt.Fprintf(w, `{"execution_id":%q,"status":"running"}`, j.Key())
	})
	if err := a.Submit(t.Context(), j); err == nil {
		t.Fatal("expected first attempt to fail")
	}
	if err := a.Submit(t.Context(), j); err != nil || posts.Load() != 2 {
		t.Fatalf("recovery made %d submissions, err = %v", posts.Load(), err)
	}
	if err := a.Cancel(t.Context(), j); err != nil || !deleted.Load() {
		t.Fatalf("cancel sent DELETE = %t, err = %v", deleted.Load(), err)
	}
}

func TestHookRequiresTracking(t *testing.T) {
	j := Job{Repo: "sample/project", Issue: 42, Base: "main"}
	a := hookActivities(t, j, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Error("attempted to start an untracked turn")
		}
		w.WriteHeader(http.StatusUnauthorized)
	})
	if err := a.Submit(t.Context(), j); err == nil {
		t.Fatal("accepted an untracked hook")
	}
}

func TestHookPoll(t *testing.T) {
	j := Job{Repo: "sample/project", Issue: 42, Base: "main"}
	const sha = "abc1234567890123456789012345678901234567"
	for _, tt := range []struct {
		id, status, commit string
		passed, fail       bool
		want               string
	}{
		{j.Key(), "queued", "", false, false, ""},
		{j.Key(), "running", "", false, false, ""},
		{j.Key(), "completed", sha, true, false, sha},
		{j.Key(), "completed", sha, false, true, ""},
		{j.Key(), "completed", "bad", true, true, ""},
		{"other", "completed", sha, true, true, ""},
		{j.Key(), "failed", "", false, true, ""},
		{j.Key(), "canceled", "", false, true, ""},
		{j.Key(), "unknown", "", false, true, ""},
	} {
		t.Run(tt.status, func(t *testing.T) {
			a := hookActivities(t, j, func(w http.ResponseWriter, r *http.Request) {
				json.NewEncoder(w).Encode(map[string]any{
					"execution_id": tt.id, "status": tt.status,
					"result": map[string]any{"tests_passed": tt.passed, "commit_sha": tt.commit},
				})
			})
			got, err := a.Poll(t.Context(), j)
			var app *temporal.ApplicationError
			nonRetryable := errors.As(err, &app) && app.NonRetryable()
			if got != tt.want || (err != nil) != tt.fail || nonRetryable != tt.fail {
				t.Fatalf("Poll = %q, %v; want %q, terminal failure = %t", got, err, tt.want, tt.fail)
			}
		})
	}
}
