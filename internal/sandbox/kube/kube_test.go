package kube

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestEKSTokenCacheRefreshesAfterTokenFor(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var authHeaders []string
	var rejectNext atomic.Bool
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		authHeaders = append(authHeaders, r.Header.Get("Authorization"))
		mu.Unlock()
		if rejectNext.Swap(false) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer apiSrv.Close()

	var presigns atomic.Int32
	c := &Client{
		Endpoint: apiSrv.URL, HTTPClient: apiSrv.Client(), TokenFor: time.Minute,
		Presign: func(context.Context) (string, error) { return fmt.Sprintf("tok-%d", presigns.Add(1)), nil },
	}
	call := func() {
		t.Helper()
		var out map[string]bool
		if err := c.API(context.Background(), http.MethodGet, "/api/v1/pods", nil, &out); err != nil {
			t.Fatalf("c.API: %v", err)
		}
	}

	call()
	call()
	c.mu.Lock()
	c.tokenAt = time.Now().Add(-2 * time.Minute)
	c.mu.Unlock()
	call()
	rejectNext.Store(true)
	call()

	if got := presigns.Load(); got != 3 {
		t.Fatalf("presigns = %d, want 3", got)
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{"Bearer tok-1", "Bearer tok-1", "Bearer tok-2", "Bearer tok-2", "Bearer tok-3"}
	if !slices.Equal(authHeaders, want) {
		t.Fatalf("authHeaders = %v, want %v", authHeaders, want)
	}
}
