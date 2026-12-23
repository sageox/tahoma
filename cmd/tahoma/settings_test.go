package main

import (
	"bytes"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/sageox/tahoma/internal/tahoma"
)

// A bad setting stops serve before it opens the database, and the error names it.
func TestServeRefusesInvalidSettings(t *testing.T) {
	for _, tc := range []struct {
		name, value string
		forbid      string
	}{
		{name: "TAHOMA_WORKERS", value: "0"},
		{name: "TAHOMA_PUBLIC_URL", value: "https://user:secretpass@tahoma.example/?token=tok123", forbid: "secretpass"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TAHOMA_DATA", t.TempDir())
			t.Setenv("TAHOMA_DATABASE_URL", "postgres://127.0.0.1:1/none?connect_timeout=1")
			t.Setenv(tc.name, tc.value)
			err := serve(tahoma.SettingsFromEnv(), slog.New(slog.NewTextHandler(io.Discard, nil)))
			if err == nil || !strings.Contains(err.Error(), tc.name) {
				t.Fatalf("%s=%s: serve = %v, want an error naming %s", tc.name, tc.value, err, tc.name)
			}
			if tc.forbid != "" && strings.Contains(err.Error(), tc.forbid) {
				t.Fatalf("%s error leaked %q: %v", tc.name, tc.forbid, err)
			}
		})
	}
}

func TestTemporalWorkerRequiresSharedSettings(t *testing.T) {
	set := tahoma.SettingsFrom(func(string) string { return "" })
	log := slog.New(slog.DiscardHandler)
	if err := temporalWorker(t.Context(), set, log); err == nil || !strings.Contains(err.Error(), "TAHOMA_SCHEDULER") {
		t.Fatalf("expected rejection before opening a Postgres scheduler database, got %v", err)
	}
	set.TurnWait = true
	if err := temporalWorker(t.Context(), set, log); err == nil || !strings.Contains(err.Error(), "TAHOMA_SECRET_KEY") {
		t.Fatalf("delay worker would generate its own secret key: %v", err)
	}
	set.TurnWait = false
	set.Scheduler = "temporal"
	if err := temporalWorker(t.Context(), set, log); err == nil || !strings.Contains(err.Error(), "TAHOMA_SECRET_KEY") {
		t.Fatalf("worker would generate its own secret key: %v", err)
	}
}

func TestLogStartupReportsAccuratePresenceFeature(t *testing.T) {
	var rawBuf bytes.Buffer
	t.Setenv("TAHOMA_PRESENCE_TOKENS", "raw-token")
	set := tahoma.SettingsFromEnv()
	logStartup(slog.New(slog.NewTextHandler(&rawBuf, nil)), &tahoma.Server{Set: set})
	if !strings.Contains(rawBuf.String(), "presence=false") {
		t.Fatalf("startup log = %q, want presence=false when only raw tokens are set", rawBuf.String())
	}

	var validBuf bytes.Buffer
	t.Setenv("TAHOMA_PRESENCE_TOKENS", tahoma.HashToken("real-token"))
	setValid := tahoma.SettingsFromEnv()
	logStartup(slog.New(slog.NewTextHandler(&validBuf, nil)), &tahoma.Server{Set: setValid})
	if !strings.Contains(validBuf.String(), "presence=true") {
		t.Fatalf("startup log = %q, want presence=true when a valid token hash is set", validBuf.String())
	}
}

func TestLogStartupReportsAuthModeAndDevWarning(t *testing.T) {
	for _, tc := range []struct {
		name     string
		env      map[string]string
		wantFeat string
		wantWarn bool
	}{
		{name: "none", env: map[string]string{}, wantFeat: "dashboard_sign_in=none", wantWarn: false},
		{name: "alb", env: map[string]string{"TAHOMA_ALB_ARN": "arn:aws:elasticloadbalancing:us-east-1:123456789012:loadbalancer/app/hd/abc"}, wantFeat: "dashboard_sign_in=alb", wantWarn: false},
		{name: "oidc", env: map[string]string{"TAHOMA_OIDC_ISSUER": "https://accounts.google.com", "TAHOMA_OIDC_CLIENT_ID": "cid", "TAHOMA_OIDC_CLIENT_SECRET": "sec", "TAHOMA_ALLOWED_EMAIL_DOMAINS": "example.com", "TAHOMA_DEFAULT_SANDBOX": "docker"}, wantFeat: "dashboard_sign_in=oidc", wantWarn: false},
		{name: "dev", env: map[string]string{"TAHOMA_DEV_USER": "dev@example.com"}, wantFeat: "dashboard_sign_in=dev", wantWarn: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			set := tahoma.SettingsFrom(func(k string) string { return tc.env[k] })
			var buf bytes.Buffer
			logStartup(slog.New(slog.NewTextHandler(&buf, nil)), &tahoma.Server{Set: set})
			got := buf.String()
			if !strings.Contains(got, tc.wantFeat) {
				t.Errorf("startup log = %q, want %s", got, tc.wantFeat)
			}
			hasWarn := strings.Contains(got, "level=WARN") && strings.Contains(got, "dev login enabled: trusting all requests to dashboard port")
			if hasWarn != tc.wantWarn {
				t.Errorf("startup log dev WARN = %v, want %v; log=%q", hasWarn, tc.wantWarn, got)
			}
		})
	}
	// OIDC with host-local default sandbox warns operators clearly at startup.
	setLocalOIDC := tahoma.SettingsFrom(func(k string) string {
		return map[string]string{
			"TAHOMA_OIDC_ISSUER":           "https://accounts.google.com",
			"TAHOMA_OIDC_CLIENT_ID":        "cid",
			"TAHOMA_OIDC_CLIENT_SECRET":    "sec",
			"TAHOMA_ALLOWED_EMAIL_DOMAINS": "example.com",
		}[k]
	})
	var localBuf bytes.Buffer
	logStartup(slog.New(slog.NewTextHandler(&localBuf, nil)), &tahoma.Server{Set: setLocalOIDC})
	if !strings.Contains(localBuf.String(), "OIDC sign-in enabled with host-local default sandbox") {
		t.Fatalf("expected OIDC local-sandbox startup warning, got %q", localBuf.String())
	}
}

func TestLogStartupReportsCommit(t *testing.T) {
	for _, tc := range []struct {
		name    string
		commit  string
		version string
		want    []string
		forbid  []string
	}{
		{name: "configured", commit: "4f3c2a1", want: []string{"commit=4f3c2a1"}, forbid: []string{"version="}},
		{name: "tagged", commit: "4f3c2a1", version: "v0.1.0", want: []string{"version=v0.1.0", "commit=4f3c2a1"}},
		{name: "default", commit: "", want: []string{"commit=" + tahoma.BuildCommit()}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			logStartup(slog.New(slog.NewTextHandler(&buf, nil)), &tahoma.Server{
				Set:        tahoma.Settings{Addr: "127.0.0.1:8080", PublicURL: "http://127.0.0.1:8080", Commit: tc.commit, Version: tc.version},
				Boot:       "boot123",
				Deployment: "dep456",
			})
			line, _, _ := strings.Cut(buf.String(), "\n")
			if !strings.Contains(line, `msg="tahoma listening"`) {
				t.Fatalf("startup line = %q, want msg=\"tahoma listening\"", line)
			}
			for _, w := range tc.want {
				if !strings.Contains(line, w) {
					t.Fatalf("startup line = %q, want %s", line, w)
				}
			}
			for _, f := range tc.forbid {
				if strings.Contains(line, f) {
					t.Fatalf("startup line = %q, must not contain %s", line, f)
				}
			}
		})
	}
}
