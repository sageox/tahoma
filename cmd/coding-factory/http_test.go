package main

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"go.temporal.io/sdk/temporal"
)

func TestWorkerScope(t *testing.T) {
	a := &activities{repo: gitJob.Repo, base: gitJob.Base}
	for _, j := range []Job{
		{Repo: "other/project", Issue: 7, Base: gitJob.Base},
		{Repo: gitJob.Repo, Issue: 7, Base: "other"},
		{Repo: gitJob.Repo, Base: gitJob.Base},
	} {
		if _, err := a.Inspect(t.Context(), j); err == nil {
			t.Fatal("expected worker to reject invalid target before making requests")
		}
	}
}

func TestRequestFailures(t *testing.T) {
	for _, code := range []int{401, 409, 429, 503} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			a := hookActivities(t, gitJob, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Retry-After", "12")
				http.Error(w, "private response", code)
			})
			_, err := a.Poll(t.Context(), gitJob)
			var app *temporal.ApplicationError
			if !errors.As(err, &app) || strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), a.hookURL) {
				t.Fatalf("expected a sanitized application error, got %v", err)
			}
			retry := code == 429 || code == 503
			if app.NonRetryable() == retry || retry && app.NextRetryDelay() != 12*time.Second {
				t.Fatalf("incorrect retry policy for HTTP %d", code)
			}
		})
	}
}
