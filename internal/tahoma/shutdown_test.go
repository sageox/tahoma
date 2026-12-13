package tahoma

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestShutdownEndsSSEStreams(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{Args: []string{"sleep 30"}})
	conv, err := r.srv.S.NewConversation("finch", "", "", "sse-shutdown")
	if err != nil {
		t.Fatal(err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	hs := &http.Server{Handler: r.srv.Handler()}
	hs.RegisterOnShutdown(r.srv.Stop)
	go hs.Serve(ln)
	baseURL := "http://" + ln.Addr().String()

	// Open dashboard SSE stream.
	dashReq, _ := http.NewRequest("GET", baseURL+"/api/conversations/"+itoa(conv.ID)+"/stream", nil)
	dashReq.Header.Set("X-Amzn-Oidc-Data", r.signedIn())
	dashResp, err := http.DefaultClient.Do(dashReq)
	if err != nil {
		t.Fatal(err)
	}
	defer dashResp.Body.Close()
	if dashResp.StatusCode != 200 {
		t.Fatalf("dashboard SSE status = %d", dashResp.StatusCode)
	}
	dashLine, err := bufio.NewReader(dashResp.Body).ReadString('\n')
	if err != nil || dashLine == "" {
		t.Fatalf("dashboard SSE initial read: %q %v", dashLine, err)
	}

	// Open AG-UI SSE stream (starts a run that sleeps 30s).
	aguiReq, _ := http.NewRequest("POST", baseURL+"/agui/finch", strings.NewReader(`{"threadId":"t1","runId":"r1","messages":[{"role":"user","content":"hi"}]}`))
	aguiReq.Header.Set("Content-Type", "application/json")
	aguiReq.Header.Set("Accept", "text/event-stream")
	aguiReq.Header.Set("X-Amzn-Oidc-Data", r.signedIn())
	aguiResp, err := http.DefaultClient.Do(aguiReq)
	if err != nil {
		t.Fatal(err)
	}
	defer aguiResp.Body.Close()
	if aguiResp.StatusCode != 200 {
		t.Fatalf("AG-UI SSE status = %d", aguiResp.StatusCode)
	}
	aguiLine, err := bufio.NewReader(aguiResp.Body).ReadString('\n')
	if err != nil || !strings.Contains(aguiLine, "RUN_STARTED") {
		t.Fatalf("AG-UI SSE initial read: %q %v", aguiLine, err)
	}

	// Shutdown with a 2s budget: both SSE streams must end promptly so Shutdown succeeds.
	sctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := hs.Shutdown(sctx); err != nil {
		t.Fatalf("Shutdown timed out with open SSE streams: %v", err)
	}
}
