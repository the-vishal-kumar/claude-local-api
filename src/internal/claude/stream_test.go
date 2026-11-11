//go:build unix

package claude

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestStreamEmitsEventsAndResult(t *testing.T) {
	dir := t.TempDir()
	argv := filepath.Join(dir, "argv")
	stub := writeStub(t, `printf '%s\n' "$@" > `+argv+`
echo '{"type":"system","subtype":"init"}'
echo
echo '{"type":"assistant","message":{}}'
echo '{"type":"result","subtype":"success","result":"done"}'
`)
	var events []string
	res, err := NewCLIRunner(Options{Bin: stub}).Stream(context.Background(), Request{Prompt: "x"},
		func(e []byte) error { events = append(events, string(e)); return nil })
	if err != nil {
		t.Fatal(err)
	}
	if res == nil || res.Result != "done" {
		t.Fatalf("res = %+v", res)
	}
	if len(events) != 3 {
		t.Fatalf("events = %q, want 3 (blank lines skipped)", events)
	}
	got, _ := os.ReadFile(argv)
	if !strings.HasPrefix(string(got), "-p\n--output-format=stream-json\n--verbose\n") {
		t.Fatalf("argv = %q", got)
	}
}

func TestStreamStopsWhenEmitFails(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	stub := writeStub(t, `echo $$ > `+pidFile+`
echo '{"type":"system"}'
sleep 300
`)
	gone := errors.New("client gone")
	start := time.Now()
	_, err := NewCLIRunner(Options{Bin: stub}).Stream(context.Background(), Request{Prompt: "x"},
		func([]byte) error { return gone })
	if !errors.Is(err, gone) {
		t.Fatalf("err = %v, want the emit error", err)
	}
	if time.Since(start) > waitDelay+2*time.Second {
		t.Fatal("Stream did not stop promptly after emit failed")
	}
	if pid := readPID(t, pidFile); alive(pid) {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		t.Fatalf("CLI %d still running after the client went away", pid)
	}
}

func TestStreamWithoutResult(t *testing.T) {
	stub := writeStub(t, "echo '{\"type\":\"system\"}'; echo boom >&2; exit 2\n")
	_, err := NewCLIRunner(Options{Bin: stub}).Stream(context.Background(), Request{Prompt: "x"},
		func([]byte) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("err = %v, want cli failure with stderr", err)
	}
}
