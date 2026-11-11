package server

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestDocsHeaders(t *testing.T) {
	rec := do(newTestServer(fakeRunner{}), http.MethodGet, "/docs", "")
	csp := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "'sha256-"+sha256Base64(docsInitJS)+"'") || !strings.Contains(csp, "frame-ancestors 'none'") {
		t.Fatalf("CSP = %q", csp)
	}
	body, _ := io.ReadAll(rec.Body)
	for _, want := range []string{swaggerUIVersion, swaggerJSSRI, swaggerCSSSRI, "supportedSubmitMethods: []"} {
		if !strings.Contains(string(body), want) {
			t.Errorf("docs page missing %q", want)
		}
	}
}
