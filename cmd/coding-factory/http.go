package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"go.temporal.io/sdk/temporal"
)

type activities struct {
	repo, base             string
	hookURL, hookKey       string
	githubURL, githubToken string
	client                 *http.Client
}

// Never let a workflow choose where the worker uses its credentials.
func (a *activities) check(j Job) error {
	if j.Issue < 1 || j.Repo != a.repo || j.Base != a.base || j.Base == j.Branch() {
		return terminal("invalid issue or target outside this worker's repository and base")
	}
	return nil
}

type httpError struct{ Code int }

func (e *httpError) Error() string { return fmt.Sprintf("HTTP %d", e.Code) }

// URLs, server error text and raw transport errors can contain secrets.
// Return only a status code and retry guidance to Temporal.
func (a *activities) request(ctx context.Context, method, url, token, key string, body, out any) error {
	var payload io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return terminal("cannot encode request")
		}
		payload = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, payload)
	if err != nil {
		return terminal("invalid request")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	resp, err := a.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("HTTP request failed")
	}
	defer resp.Body.Close()
	if code := resp.StatusCode; code < 200 || code >= 300 {
		retry := code >= 500 || code == 408 || code == 429 ||
			(code == 403 && (resp.Header.Get("Retry-After") != "" || resp.Header.Get("X-RateLimit-Remaining") == "0"))
		opts := temporal.ApplicationErrorOptions{NonRetryable: !retry, Cause: &httpError{Code: code}}
		if seconds, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && seconds > 0 {
			opts.NextRetryDelay = time.Duration(min(seconds, 86400)) * time.Second
		}
		return temporal.NewApplicationErrorWithOptions("service request failed", "HTTP", opts)
	}
	const maxResponse = 2 << 20
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil {
		return errors.New("reading HTTP response failed")
	}
	if len(b) > maxResponse || json.Unmarshal(b, out) != nil {
		return terminal("invalid or oversized JSON response")
	}
	return nil
}
