package server

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/the-vishal-kumar/claude-local-api/src/internal/claude"
)

// fakeStreamer implements claude.Streamer.
type fakeStreamer struct {
	fakeRunner
	events []string
	err    error
}

func (f fakeStreamer) Stream(_ context.Context, _ claude.Request, emit func([]byte) error) (*claude.Result, error) {
	for _, e := range f.events {
		if err := emit([]byte(e)); err != nil {
			return nil, err
		}
	}
	return f.result, f.err
}

func TestStreamNDJSON(t *testing.T) {
	h := newTestServer(fakeStreamer{
		fakeRunner: fakeRunner{result: &claude.Result{Result: "done"}},
		events:     []string{`{"type":"system"}`, `{"type":"result","result":"done"}`},
	})
	rec := doWith(h, `{"prompt":"hi","stream":true}`, nil)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/x-ndjson" {
		t.Fatalf("status %d, content-type %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	if got := rec.Body.String(); got != "{\"type\":\"system\"}\n{\"type\":\"result\",\"result\":\"done\"}\n" {
		t.Fatalf("body = %q", got)
	}
}

func TestStreamErrors(t *testing.T) {
	// Failure before any event: a normal status code.
	h := newTestServer(fakeStreamer{err: errors.New("cli missing")})
	if rec := doWith(h, `{"prompt":"hi","stream":true}`, nil); rec.Code != http.StatusBadGateway {
		t.Fatalf("early failure: got %d, want 502", rec.Code)
	}
	// Failure after streaming began: a final error event.
	h = newTestServer(fakeStreamer{events: []string{`{"type":"system"}`}, err: errors.New("boom")})
	rec := doWith(h, `{"prompt":"hi","stream":true}`, nil)
	lines := strings.Split(strings.TrimSpace(rec.Body.String()), "\n")
	if rec.Code != http.StatusOK || len(lines) != 2 || lines[1] != `{"error":"task failed","type":"error"}` {
		t.Fatalf("late failure: %d %q", rec.Code, lines)
	}
	// A runner without streaming support.
	if rec := doWith(newTestServer(fakeRunner{}), `{"prompt":"hi","stream":true}`, nil); rec.Code != http.StatusNotImplemented {
		t.Fatalf("no streamer: got %d, want 501", rec.Code)
	}
	// stream cannot be combined with file I/O.
	ws := newTestServerWS(fakeStreamer{}, &fakeWorkspace{run: &fakeRun{dir: "/ws"}})
	if rec := doWith(ws, `{"prompt":"hi","stream":true,"delivery":"zip"}`, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("stream + zip: got %d, want 400", rec.Code)
	}
}
