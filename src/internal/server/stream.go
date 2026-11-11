package server

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/the-vishal-kumar/claude-local-api/src/internal/claude"
)

// streamRun serves a "stream": true request as NDJSON: one CLI stream-json
// event per line, flushed as it arrives, ending with the CLI's result event.
//
// The status line goes out with the first event. An error before that gets
// the usual JSON error response and status code; an error after it is sent
// as a final {"type":"error","error":"..."} line, because the 200 is already
// on the wire.
func (s *Server) streamRun(ctx context.Context, w http.ResponseWriter, req claude.Request) {
	streamer, ok := s.runner.(claude.Streamer)
	if !ok {
		s.writeError(w, http.StatusNotImplemented, "streaming is not supported by this runner")
		return
	}
	rc := http.NewResponseController(w)
	started := false
	emit := func(event []byte) error {
		if !started {
			started = true
			h := w.Header()
			h.Set("Content-Type", "application/x-ndjson")
			h.Set("Cache-Control", "no-store")
			h.Set("X-Content-Type-Options", "nosniff")
			w.WriteHeader(http.StatusOK)
		}
		if _, err := w.Write(append(event, '\n')); err != nil {
			return err
		}
		if err := rc.Flush(); err != nil && err != http.ErrNotSupported {
			return err
		}
		return nil
	}

	_, err := streamer.Stream(ctx, req, emit)
	if err == nil {
		return
	}
	if !started {
		s.writeRunError(w, err)
		return
	}
	s.logger.Error("stream ended with an error", "error", err)
	msg := "task failed"
	switch {
	case ctx.Err() == context.DeadlineExceeded:
		msg = "task timed out"
	case ctx.Err() != nil:
		return // client gone
	}
	line, _ := json.Marshal(map[string]string{"type": "error", "error": msg})
	_ = emit(line)
}
