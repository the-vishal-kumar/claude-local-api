package server

import (
	"net/http"
	"testing"

	"github.com/the-vishal-kumar/claude-local-api/src/internal/claude"
)

func TestRejectsFlagInjectionInValues(t *testing.T) {
	h := newTestServer(fakeRunner{result: &claude.Result{Result: "ok"}})
	for name, body := range map[string]string{
		"session_id flag":   `{"prompt":"hi","session_id":"--dangerously-skip-permissions"}`,
		"session_id title":  `{"prompt":"hi","session_id":"my session"}`,
		"model flag":        `{"prompt":"hi","model":"--dangerously-skip-permissions"}`,
		"model space":       `{"prompt":"hi","model":"opus --x"}`,
		"negative budget":   `{"prompt":"hi","max_budget_usd":-1}`,
		"trailing garbage":  `{"prompt":"hi"} {"prompt":"again"}`,
		"trailing non-json": `{"prompt":"hi"}x`,
	} {
		if rec := doWith(h, body, nil); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: got %d, want 400 (%s)", name, rec.Code, rec.Body)
		}
	}
	for name, body := range map[string]string{
		"uuid session": `{"prompt":"hi","session_id":"0b6c9a1e-8f43-4c1a-9d0e-2f6a7b8c9d0e"}`,
		"model alias":  `{"prompt":"hi","model":"sonnet"}`,
		"model id":     `{"prompt":"hi","model":"claude-opus-4-1[1m]"}`,
		"trailing ws":  "{\"prompt\":\"hi\"}\n  ",
	} {
		if rec := doWith(h, body, nil); rec.Code != http.StatusOK {
			t.Errorf("%s: got %d, want 200 (%s)", name, rec.Code, rec.Body)
		}
	}
}
