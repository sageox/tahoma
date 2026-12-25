package kube

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/coder/websocket"
)

// Client talks to a Kubernetes API server: REST JSON calls and v5.channel.k8s.io
// WebSocket exec streams, authenticated with cached presigned bearer tokens.
type Client struct {
	Endpoint   string
	HTTPClient *http.Client
	Presign    func(context.Context) (string, error)
	TokenFor   time.Duration

	mu      sync.Mutex
	token   string
	tokenAt time.Time
}

// EKSToken is a token EKS accepts as proof of AWS identity: a GetCallerIdentity
// request presigned with the cluster's name in the signed header x-k8s-aws-id.
func EKSToken(ctx context.Context, cfg aws.Config, cluster string) (string, error) {
	req, err := sts.NewPresignClient(sts.NewFromConfig(cfg)).PresignGetCallerIdentity(ctx, &sts.GetCallerIdentityInput{},
		sts.WithPresignClientFromClientOptions(sts.WithAPIOptions(
			smithyhttp.AddHeaderValue("x-k8s-aws-id", cluster),
			smithyhttp.AddHeaderValue("X-Amz-Expires", "60"),
		)))
	if err != nil {
		return "", fmt.Errorf("nitro: signing an EKS token: %w", err)
	}
	return "k8s-aws-v1." + base64.RawURLEncoding.EncodeToString([]byte(req.URL)), nil
}

// Bearer returns the cached bearer token, refreshing it via Presign when due.
func (c *Client) Bearer(ctx context.Context) (string, error) { return c.bearer(ctx) }

func (c *Client) bearer(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token == "" || time.Since(c.tokenAt) >= c.TokenFor {
		tok, err := c.Presign(ctx)
		if err != nil {
			return "", err
		}
		c.token, c.tokenAt = tok, time.Now()
	}
	return c.token, nil
}

func (c *Client) refused(tok string) {
	c.mu.Lock()
	if c.token == tok {
		c.token = ""
	}
	c.mu.Unlock()
}

// APIError is the API server's answer to a request it refused: the HTTP status, and the
// reason and message of the Kubernetes Status in its body.
type APIError struct {
	Method, Path    string
	Code            int
	Reason, Message string
	RetryAfter      time.Duration
}

func (e *APIError) Error() string {
	return fmt.Sprintf("nitro %s %s: %d %s: %s", e.Method, e.Path, e.Code, e.Reason, e.Message)
}

// newAPIError parses a non-2xx Kubernetes HTTP response into an APIError.
func newAPIError(method, path string, resp *http.Response) *APIError {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<10))
	e := &APIError{Method: method, Path: path, Code: resp.StatusCode}
	var st struct{ Reason, Message string }
	if json.Unmarshal(body, &st) == nil && st.Message != "" {
		e.Reason, e.Message = st.Reason, st.Message
	} else {
		e.Message = string(bytes.TrimSpace(body))
	}
	if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && s > 0 {
		e.RetryAfter = time.Duration(s) * time.Second
	}
	return e
}

// Code returns the HTTP status code of an APIError, or 0 for other errors.
func Code(err error) int {
	var e *APIError
	if errors.As(err, &e) {
		return e.Code
	}
	return 0
}

// API sends a JSON request to the Kubernetes API server and decodes a 2xx response
// into out. On 401 it invalidates the cached token and retries once.
func (c *Client) API(ctx context.Context, method, path string, body, out any) error {
	var data []byte
	if body != nil {
		data, _ = json.Marshal(body)
	}
	for retried := false; ; retried = true {
		tok, err := c.bearer(ctx)
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, method, c.Endpoint+path, bytes.NewReader(data))
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Accept", "application/json")
		if method == http.MethodPatch {
			req.Header.Set("Content-Type", "application/json-patch+json")
		} else {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := c.HTTPClient.Do(req)
		if err != nil {
			return err
		}
		if resp.StatusCode == http.StatusUnauthorized && !retried {
			resp.Body.Close()
			c.refused(tok)
			continue
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 300 {
			return newAPIError(method, path, resp)
		}
		if out == nil {
			return nil
		}
		return json.NewDecoder(resp.Body).Decode(out)
	}
}

// Dial opens a v5.channel.k8s.io WebSocket exec stream, retrying once on 401.
func (c *Client) Dial(ctx context.Context, path string) (*websocket.Conn, error) {
	short, _, _ := strings.Cut(path, "?")
	for retried := false; ; retried = true {
		tok, err := c.bearer(ctx)
		if err != nil {
			return nil, err
		}
		conn, resp, err := websocket.Dial(ctx, c.Endpoint+path, &websocket.DialOptions{
			HTTPClient:   c.HTTPClient,
			HTTPHeader:   http.Header{"Authorization": {"Bearer " + tok}},
			Subprotocols: []string{"v5.channel.k8s.io"},
		})
		if resp != nil && resp.StatusCode == http.StatusUnauthorized && !retried {
			c.refused(tok)
			continue
		}
		if err != nil {
			if resp != nil && resp.StatusCode != http.StatusSwitchingProtocols {
				return nil, newAPIError("GET", short, resp)
			}
			return nil, fmt.Errorf("nitro exec %s: %w", short, err)
		}
		if conn.Subprotocol() != "v5.channel.k8s.io" {
			conn.CloseNow()
			return nil, fmt.Errorf("nitro exec %s: the API server does not speak v5.channel.k8s.io", short)
		}
		conn.SetReadLimit(4 << 20)
		return conn, nil
	}
}

// Ping periodically pings a WebSocket connection until ctx ends, closing it if a pong
// takes longer than half the interval.
func Ping(ctx context.Context, c *websocket.Conn, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		pctx, cancel := context.WithTimeout(ctx, every/2)
		err := c.Ping(pctx)
		cancel()
		if err != nil {
			c.CloseNow()
			return
		}
	}
}

// Pod is the subset of a Kubernetes Pod read by sandbox providers.
type Pod struct {
	Metadata struct {
		UID               string
		DeletionTimestamp *string
		Annotations       map[string]string
	}
	Spec struct {
		Containers []struct {
			Name, Image string
			Resources   struct{ Requests struct{ CPU, Memory string } }
		}
	}
	Status struct {
		Phase, Reason, Message string
		Conditions             []struct{ Type, Status, Message string }
		InitContainerStatuses  []Container
		ContainerStatuses      []Container
	}
}

// ContainerState is the subset of a Kubernetes ContainerState read by sandbox providers.
type ContainerState struct {
	Waiting    *struct{ Reason, Message string }
	Terminated *struct {
		Reason, Message string
		ExitCode        int
	}
}

// Container is the subset of a Kubernetes ContainerStatus read by sandbox providers.
type Container struct {
	Name      string
	State     ContainerState
	LastState ContainerState
}

// ExitCode decodes a Kubernetes v5 exec status channel payload into an exit code.
func ExitCode(status []byte) (int, error) {
	var st struct {
		Status, Reason, Message string
		Details                 struct {
			Causes []struct{ Reason, Message string }
		}
	}
	if err := json.Unmarshal(status, &st); err != nil {
		return 0, fmt.Errorf("unreadable exit status %q", status)
	}
	if st.Status == "Success" {
		return 0, nil
	}
	if st.Reason == "NonZeroExitCode" {
		for _, c := range st.Details.Causes {
			if n, err := strconv.Atoi(c.Message); c.Reason == "ExitCode" && err == nil {
				return n, nil
			}
		}
	}
	return 0, errors.New(cmp.Or(st.Message, string(status)))
}
