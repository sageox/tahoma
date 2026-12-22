package main

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strings"
)

type execution struct {
	ID     string `json:"execution_id"`
	Status string `json:"status"`
	Result struct {
		TestsPassed bool   `json:"tests_passed"`
		CommitSHA   string `json:"commit_sha"`
	} `json:"result"`
}

func (a *activities) callHook(ctx context.Context, j Job, method string) (execution, error) {
	var reply execution
	if err := a.check(j); err != nil {
		return reply, err
	}
	url, key := a.hookURL+"/executions/"+j.Key(), ""
	var body any
	if method == http.MethodPost {
		url, key = a.hookURL, j.Key()
		body = struct {
			Job
			Branch string `json:"branch"`
		}{j, j.Branch()}
	}
	if err := a.request(ctx, method, url, a.hookKey, key, body, &reply); err != nil {
		return execution{}, err
	}
	if reply.ID != j.Key() {
		return execution{}, terminal("unexpected webhook execution ID")
	}
	return reply, nil
}

func missingExecution(err error) bool {
	var e *httpError
	return errors.As(err, &e) && e.Code == http.StatusNotFound
}

func (a *activities) Submit(ctx context.Context, j Job) error {
	// An ordinary hook refuses execution lookups. Check before starting a turn.
	if _, err := a.callHook(ctx, j, http.MethodGet); err != nil && !missingExecution(err) {
		return err
	}
	// Re-POST even on recovery. Tahoma checks the original bytes for this key
	// and returns the existing execution without starting another turn.
	_, err := a.callHook(ctx, j, http.MethodPost)
	return err
}

var commitSHA = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)

func (a *activities) Poll(ctx context.Context, j Job) (string, error) {
	reply, err := a.callHook(ctx, j, http.MethodGet)
	if err != nil {
		return "", err
	}
	switch reply.Status {
	case "queued", "running":
		return "", nil
	case "completed":
		if !reply.Result.TestsPassed || !commitSHA.MatchString(reply.Result.CommitSHA) {
			return "", terminal("coworker did not report a tested commit")
		}
		return strings.ToLower(reply.Result.CommitSHA), nil
	case "failed", "canceled":
		return "", terminal("webhook execution %s", reply.Status)
	default:
		return "", terminal("unexpected webhook execution status")
	}
}

func (a *activities) Cancel(ctx context.Context, j Job) error {
	_, err := a.callHook(ctx, j, http.MethodDelete)
	if missingExecution(err) {
		return nil
	}
	return err
}
