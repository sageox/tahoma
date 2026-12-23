// Package dreambatch submits bounded, independent text completions to provider
// batch APIs. Request and job IDs are opaque. Callers keep the ownership map.
package dreambatch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

type Client struct {
	Provider, BaseURL, Key, Model string
	HTTP                          *http.Client
}

type Request struct{ ID, System, Input string }

type Result struct {
	ID, Text                  string
	Failed                    bool
	InputTokens, OutputTokens int64
}

type Job struct{ ID, InputFile, OutputFile, ErrorFile string }

const (
	maxRequests = 32
	maxTokens   = 2048
	maxLine     = 128 << 10
)

var (
	// ErrRejected means no billable batch was accepted. Other Submit errors
	// are ambiguous, including malformed responses after sending a batch.
	ErrRejected = errors.New("batch submission rejected")
	errInvalid  = errors.New("invalid batch provider response")
	requestID   = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	providerID  = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
)

func (c Client) origin() string {
	if c.BaseURL != "" {
		return strings.TrimSuffix(c.BaseURL, "/")
	}
	if c.Provider == "anthropic" {
		return "https://api.anthropic.com"
	}
	return "https://api.openai.com"
}

func (c Client) Validate() error {
	if c.Provider != "anthropic" && c.Provider != "openai" {
		return errors.New("batch provider must be anthropic or openai")
	}
	if strings.TrimSpace(c.Key) == "" || strings.ContainsAny(c.Key, "\r\n") || strings.TrimSpace(c.Model) == "" {
		return errors.New("batch provider requires an API key and model")
	}
	u, err := url.Parse(c.origin())
	if err != nil || u.Hostname() == "" || u.User != nil || u.Path != "" || strings.ContainsAny(c.BaseURL, "?#") ||
		(u.Scheme != "https" && !(u.Scheme == "http" && net.ParseIP(u.Hostname()).IsLoopback())) {
		return errors.New("batch provider URL must be an HTTPS origin")
	}
	return nil
}

// Submit makes one attempt. Even on error the returned job can contain an
// uploaded input file. Never resubmit after an ambiguous error.
func (c Client) Submit(ctx context.Context, batchID string, reqs []Request) (Job, error) {
	if err := c.Validate(); err != nil {
		return Job{}, fmt.Errorf("%w: %w", ErrRejected, err)
	}
	if !requestID.MatchString(batchID) || len(reqs) == 0 || len(reqs) > maxRequests {
		return Job{}, ErrRejected
	}
	seen := make(map[string]bool)
	for _, r := range reqs {
		if !requestID.MatchString(r.ID) || seen[r.ID] || len(r.Input) > 96<<10 || len(r.System) > 16<<10 ||
			strings.TrimSpace(r.Input) == "" || strings.TrimSpace(r.System) == "" || !utf8.ValidString(r.Input) || !utf8.ValidString(r.System) {
			return Job{}, ErrRejected
		}
		seen[r.ID] = true
	}
	if c.Provider == "anthropic" {
		return c.submitAnthropic(ctx, reqs)
	}
	return c.submitOpenAI(ctx, batchID, reqs)
}

// Poll returns no results until the batch ends. Match the returned IDs against
// the original request set before using any text, never by position.
func (c Client) Poll(ctx context.Context, job Job) (Job, []Result, bool, error) {
	if err := c.Validate(); err != nil {
		return job, nil, false, err
	}
	if !providerID.MatchString(job.ID) {
		return job, nil, false, errInvalid
	}
	if c.Provider == "anthropic" {
		return c.pollAnthropic(ctx, job)
	}
	return c.pollOpenAI(ctx, job)
}

// Cleanup removes a finished batch's stored data. Attempt every known file
// even if another delete fails. Missing resources are already clean.
func (c Client) Cleanup(ctx context.Context, job Job) error {
	if err := c.Validate(); err != nil {
		return err
	}
	path, ids := "/v1/files/", []string{job.InputFile, job.OutputFile, job.ErrorFile}
	if c.Provider == "anthropic" {
		path, ids = anthropicBatches+"/", []string{job.ID}
	}
	var failed error
	for _, id := range ids {
		if id == "" {
			continue
		}
		if !providerID.MatchString(id) {
			failed = errInvalid
			continue
		}
		if _, err := c.call(ctx, "DELETE", path+id, "", nil, maxLine); err != nil {
			failed = err
		}
	}
	return failed
}

// The provider can echo private input in any error, including redirects.
// Keep transport errors, response bodies and headers out of activity errors.
func (c Client) call(ctx context.Context, method, path, contentType string, body io.Reader, limit int) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.origin()+path, body)
	if err != nil {
		return nil, errors.New("invalid batch request")
	}
	req.GetBody = nil // no replay of a paid submission
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if c.Provider == "anthropic" {
		req.Header.Set("x-api-key", c.Key)
		req.Header.Set("anthropic-version", "2023-06-01")
	} else {
		req.Header.Set("Authorization", "Bearer "+c.Key)
	}
	var client http.Client
	if c.HTTP != nil {
		client = *c.HTTP
	}
	if client.Timeout <= 0 || client.Timeout > time.Minute {
		client.Timeout = time.Minute
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return nil, errors.New("batch provider request failed")
	}
	defer resp.Body.Close()
	status := resp.StatusCode
	if method == "DELETE" && (status == http.StatusNotFound || status == http.StatusNoContent) {
		return nil, nil
	}
	// A 206 response can end on a complete JSONL record while omitting
	// subsequent results. We never request ranges.
	if status != http.StatusOK && !(method == "POST" && status == http.StatusCreated) {
		if method == "POST" {
			switch status {
			case 400, 401, 402, 403, 404, 405, 413, 415, 422, 429:
				return nil, fmt.Errorf("%w (HTTP %d)", ErrRejected, status)
			}
		}
		return nil, fmt.Errorf("batch provider returned HTTP %d", status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, int64(limit)+1))
	if err != nil || len(data) > limit {
		return nil, errInvalid
	}
	return data, nil
}

func (c Client) postID(ctx context.Context, path, contentType string, body io.Reader) (string, error) {
	data, err := c.call(ctx, "POST", path, contentType, body, maxLine)
	if err != nil {
		return "", err
	}
	var meta struct{ ID string }
	if !decode(data, &meta) || !providerID.MatchString(meta.ID) {
		return "", errInvalid
	}
	return meta.ID, nil
}

// Read exactly one JSON object per line. Duplicate IDs, including duplicates
// across OpenAI output and error files, invalidate the entire download.
func (c Client) results(ctx context.Context, path string, prior []Result, parse func([]byte) (Result, error)) ([]Result, error) {
	data, err := c.call(ctx, "GET", path, "", nil, maxRequests*maxLine)
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, errInvalid
	}
	for line := range bytes.Lines(data) {
		if len(line) > maxLine || len(prior) >= maxRequests {
			return nil, errInvalid
		}
		r, err := parse(line)
		if err != nil || !requestID.MatchString(r.ID) || slices.ContainsFunc(prior, func(p Result) bool { return p.ID == r.ID }) ||
			r.InputTokens < 0 || r.InputTokens > 1<<20 || r.OutputTokens < 0 || r.OutputTokens > maxTokens {
			return nil, errInvalid
		}
		if strings.TrimSpace(r.Text) == "" || strings.ContainsRune(r.Text, 0) {
			r.Failed, r.Text = true, ""
		}
		prior = append(prior, r)
	}
	return prior, nil
}

// encoding/json silently merges duplicate keys, even case variants. Reject
// ambiguous envelopes before relying on an ID, stop reason or content.
func decode(data []byte, dst any) bool {
	if !utf8.Valid(data) || json.Unmarshal(data, dst) != nil {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	return uniqueKeys(d, 0)
}

func uniqueKeys(d *json.Decoder, depth int) bool {
	tok, err := d.Token()
	if err != nil || depth > 32 {
		return false
	}
	if tok != json.Delim('{') && tok != json.Delim('[') {
		return true
	}
	seen := make(map[string]bool)
	for d.More() {
		if tok == json.Delim('{') {
			name, err := d.Token()
			key, ok := name.(string)
			if !ok || err != nil {
				return false
			}
			key = strings.ToLower(strings.ToUpper(key))
			if seen[key] {
				return false
			}
			seen[key] = true
		}
		if !uniqueKeys(d, depth+1) {
			return false
		}
	}
	_, err = d.Token()
	return err == nil
}
