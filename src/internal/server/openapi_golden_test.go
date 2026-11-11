package server

import (
	"bytes"
	"flag"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

var update = flag.Bool("update", false, "rewrite api/openapi.json from the code")

// TestOpenAPIGolden keeps the committed spec (api/openapi.json) identical to
// what the server serves at /openapi.json. Regenerate it with
// `make openapi` (go test ./src/internal/server -run TestOpenAPIGolden -update).
func TestOpenAPIGolden(t *testing.T) {
	rec := do(newTestServer(fakeRunner{}), http.MethodGet, "/openapi.json", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	got := append(rec.Body.Bytes(), '\n')
	path := filepath.Join("..", "..", "..", "api", "openapi.json")
	if *update {
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run `make openapi`)", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("api/openapi.json is out of date; run `make openapi` and commit the result")
	}
}
