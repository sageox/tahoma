package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"testing"
	"time"
)

func TestShutdownWaitsForInFlightRequest(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		io.WriteString(w, "completed-in-flight")
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	hs := newHTTPServer(ln.Addr().String(), h)
	ctx, cancel := context.WithCancel(context.Background())

	afterDrainRan := make(chan bool, 1)
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- serveHTTP(ctx, hs, ln, 5*time.Second, nil, func() {
			select {
			case <-release:
				afterDrainRan <- true
			default:
				afterDrainRan <- false
			}
		})
	}()

	respCh := make(chan string, 1)
	errCh := make(chan error, 1)
	go func() {
		resp, err := http.Get("http://" + ln.Addr().String() + "/slow")
		if err != nil {
			errCh <- err
			return
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			errCh <- err
			return
		}
		respCh <- string(b)
	}()

	<-started
	cancel()

	// serveHTTP must NOT return while the in-flight request is still running.
	select {
	case err := <-serveDone:
		t.Fatalf("serveHTTP returned before in-flight request finished (err=%v)", err)
	case <-time.After(150 * time.Millisecond):
	}

	close(release)

	select {
	case err := <-errCh:
		t.Fatalf("client error: %v", err)
	case body := <-respCh:
		if body != "completed-in-flight" {
			t.Fatalf("body = %q, want completed-in-flight", body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("client never received response")
	}

	select {
	case err := <-serveDone:
		if err != nil {
			t.Fatalf("serveHTTP: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serveHTTP did not return after in-flight request finished")
	}
	if ok := <-afterDrainRan; !ok {
		t.Fatal("afterDrain ran before in-flight request finished")
	}
}

func TestNewHTTPServerSetsTimeouts(t *testing.T) {
	hs := newHTTPServer("127.0.0.1:0", http.NotFoundHandler())
	if hs.ReadTimeout == 0 {
		t.Fatal("newHTTPServer left ReadTimeout unset")
	}
	if hs.IdleTimeout == 0 {
		t.Fatal("newHTTPServer left IdleTimeout unset")
	}
}
