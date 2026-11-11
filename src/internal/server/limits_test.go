package server

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/the-vishal-kumar/claude-local-api/src/internal/claude"
)

// against the task's cwd (where the CLI resolves it), and that the runner
// receives absolute paths.
// blockingRunner holds every task until release is closed.
type blockingRunner struct {
	started chan struct{}
	release chan struct{}
}

func (b *blockingRunner) Run(ctx context.Context, _ claude.Request) (*claude.Result, error) {
	b.started <- struct{}{}
	select {
	case <-b.release:
		return &claude.Result{Result: "ok"}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestConcurrencyLimit(t *testing.T) {
	br := &blockingRunner{started: make(chan struct{}, 2), release: make(chan struct{})}
	h := New(Options{Runner: br, TaskTimeout: 5 * time.Second, MaxBodyBytes: 1 << 20, MaxConcurrent: 1}).Handler()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		if rec := doWith(h, `{"prompt":"first"}`, nil); rec.Code != http.StatusOK {
			t.Errorf("first task: %d", rec.Code)
		}
	}()
	<-br.started

	rec := doWith(h, `{"prompt":"second"}`, nil)
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("second task: got %d (Retry-After %q), want 429", rec.Code, rec.Header().Get("Retry-After"))
	}
	close(br.release)
	wg.Wait()

	// The slot is free again.
	br.release = make(chan struct{})
	close(br.release)
	if rec := doWith(h, `{"prompt":"third"}`, nil); rec.Code != http.StatusOK {
		t.Fatalf("after release: %d", rec.Code)
	}
}

// TestClientDisconnectStopsTask drives a real HTTP server: the client hangs
// up mid-task and the runner must see its context cancelled.
func TestClientDisconnectStopsTask(t *testing.T) {
	br := &blockingRunner{started: make(chan struct{}, 1), release: make(chan struct{})}
	stopped := make(chan error, 1)
	runner := runnerFunc(func(ctx context.Context, req claude.Request) (*claude.Result, error) {
		res, err := br.Run(ctx, req)
		stopped <- err
		return res, err
	})
	srv := httptest.NewServer(New(Options{Runner: runner, TaskTimeout: time.Minute, MaxBodyBytes: 1 << 20}).Handler())
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/v1/run", strings.NewReader(`{"prompt":"hi"}`))
	req.Header.Set("Content-Type", "application/json")
	go func() { <-br.started; cancel() }()
	if _, err := http.DefaultClient.Do(req); err == nil {
		t.Fatal("request should have been cancelled")
	}
	select {
	case err := <-stopped:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("runner stopped with %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		close(br.release)
		t.Fatal("task kept running after the client disconnected")
	}
}

type runnerFunc func(context.Context, claude.Request) (*claude.Result, error)

func (f runnerFunc) Run(ctx context.Context, req claude.Request) (*claude.Result, error) {
	return f(ctx, req)
}

func TestSlowBodyIsCutOff(t *testing.T) {
	srv := httptest.NewServer(New(Options{Runner: fakeRunner{result: &claude.Result{}}, TaskTimeout: time.Second,
		MaxBodyBytes: 1 << 20, BodyReadTimeout: 200 * time.Millisecond}).Handler())
	defer srv.Close()

	conn, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// Promise 100 bytes, send 10, then stall.
	fmt.Fprint(conn, "POST /v1/run HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{\"prompt\":")
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("no response before the client deadline: %v", err)
	}
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
}
