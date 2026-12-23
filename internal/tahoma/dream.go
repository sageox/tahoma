package tahoma

import (
	"context"
	"errors"

	"github.com/sageox/tahoma/internal/dreambatch"
)

// Only opaque IDs and counts leave the activities. Each source is frozen and
// sealed separately, even when two requests share a provider batch.
type dreamSource struct {
	Kind, Coworker, Instance, Topic, Input, Box, Home string
	Revision                                          int
	Claim, Head                                       int64
	Runs                                              []int64
}

var (
	errDreamStale    = errors.New("dream source changed")
	errDreamStore    = errors.New("dream store unavailable")
	errDreamProvider = errors.New("dream provider unavailable")
)

type dreamProvider interface {
	Submit(context.Context, string, []dreambatch.Request) (dreambatch.Job, error)
	Poll(context.Context, dreambatch.Job) (dreambatch.Job, []dreambatch.Result, bool, error)
	Cleanup(context.Context, dreambatch.Job) error
}

type dreamService struct {
	key         string // Reject accidental disclosure in a request or result.
	s           *Server
	provider    dreamProvider
	name, model string
	dailyLimit  int
}
