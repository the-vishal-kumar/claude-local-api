package server

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/the-vishal-kumar/claude-local-api/src/internal/claude"
)

// TestAddDirsResolveAgainstCWD pins that a relative add_dir is checked
func TestAddDirsResolveAgainstCWD(t *testing.T) {
	root, _ := filepath.EvalSymlinks(t.TempDir())
	repo := filepath.Join(root, "repo")
	if err := os.MkdirAll(filepath.Join(repo, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	cr := &capturingRunner{result: &claude.Result{Result: "ok"}}
	h := New(Options{Runner: cr, TaskTimeout: time.Second, MaxBodyBytes: 1 << 20,
		AllowedRoots: []string{repo}, DefaultCWD: repo}).Handler()

	if rec := doWith(h, `{"prompt":"hi","cwd":"`+repo+`","add_dirs":["docs"]}`, nil); rec.Code != http.StatusOK {
		t.Fatalf("relative add_dir inside cwd: %d %s", rec.Code, rec.Body)
	}
	if want := filepath.Join(repo, "docs"); len(cr.got.AddDirs) != 1 || cr.got.AddDirs[0] != want {
		t.Fatalf("add_dirs = %q, want [%q]", cr.got.AddDirs, want)
	}
	// "../" from the repo leaves the only allowed root.
	if rec := doWith(h, `{"prompt":"hi","cwd":"`+repo+`","add_dirs":[".."]}`, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("add_dir escaping cwd: got %d, want 400", rec.Code)
	}
	// Without cwd, relative add_dirs resolve against the default cwd.
	if rec := doWith(h, `{"prompt":"hi","add_dirs":["docs"]}`, nil); rec.Code != http.StatusOK {
		t.Fatalf("relative add_dir against default cwd: %d %s", rec.Code, rec.Body)
	}
}
