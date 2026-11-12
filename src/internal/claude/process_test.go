//go:build unix

package claude

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// writeStub writes an executable shell script that stands in for the Claude
// CLI and returns its path.
func writeStub(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "claude")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// alive reports whether a process with this pid still exists (and is not a
// zombie waiting to be reaped by the test process).
func alive(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return false
	}
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		if _, perr := os.Stat("/proc/self/stat"); perr != nil {
			return true // no procfs: trust kill(0)
		}
		// procfs is there, so the process was reaped between kill(0) and
		// the read: it's gone.
		return false
	}
	fields := strings.Fields(string(stat))
	return len(fields) < 3 || fields[2] != "Z"
}

func readPID(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(path); err == nil && len(strings.TrimSpace(string(b))) > 0 {
			pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
			if err != nil {
				t.Fatal(err)
			}
			return pid
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("stub never wrote %s", path)
	return 0
}

func TestRunParsesResultAndPassesArgv(t *testing.T) {
	dir := t.TempDir()
	argv := filepath.Join(dir, "argv")
	stub := writeStub(t, `for a in "$@"; do printf '%s\n' "$a"; done > `+argv+`
pwd >> `+argv+`
echo '{"type":"result","subtype":"success","result":"hi","session_id":"s"}'
`)
	r := NewCLIRunner(Options{Bin: stub, DefaultCWD: dir, DefaultPermissionMode: "plan"})
	res, err := r.Run(context.Background(), Request{Prompt: "-p; rm -rf / #"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Result != "hi" || res.SessionID != "s" {
		t.Fatalf("result = %+v", res)
	}
	got, _ := os.ReadFile(argv)
	lines := strings.Split(strings.TrimSpace(string(got)), "\n")
	want := []string{"-p", "--output-format=json", "--permission-mode=plan", "--", "-p; rm -rf / #"}
	if strings.Join(lines[:len(lines)-1], "|") != strings.Join(want, "|") {
		t.Fatalf("argv = %q, want %q", lines[:len(lines)-1], want)
	}
	if real, _ := filepath.EvalSymlinks(dir); lines[len(lines)-1] != real && lines[len(lines)-1] != dir {
		t.Fatalf("cwd = %q, want %q", lines[len(lines)-1], dir)
	}
}

func TestRunNonZeroExitWithoutJSON(t *testing.T) {
	stub := writeStub(t, "echo 'not logged in' >&2; exit 3\n")
	_, err := NewCLIRunner(Options{Bin: stub}).Run(context.Background(), Request{Prompt: "x"})
	if err == nil || !strings.Contains(err.Error(), "not logged in") {
		t.Fatalf("err = %v, want the CLI's stderr", err)
	}
}

func TestRunNonZeroExitWithJSONStillParses(t *testing.T) {
	stub := writeStub(t, `echo '{"type":"result","subtype":"error_max_turns","is_error":true}'; exit 1`+"\n")
	res, err := NewCLIRunner(Options{Bin: stub}).Run(context.Background(), Request{Prompt: "x"})
	if err != nil || !res.IsError || res.Subtype != "error_max_turns" {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
}

// TestRunTimeoutKillsProcessTree is the regression test for orphaned agent
// tools: the stub starts a background child that keeps stdout open, then
// hangs. A timeout must return promptly and leave neither process running.
func TestRunTimeoutKillsProcessTree(t *testing.T) {
	dir := t.TempDir()
	childPID := filepath.Join(dir, "child.pid")
	stub := writeStub(t, `sleep 300 &
echo $! > `+childPID+`
sleep 300
`)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := NewCLIRunner(Options{Bin: stub}).Run(ctx, Request{Prompt: "x"})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want DeadlineExceeded", err)
	}
	if d := time.Since(start); d > waitDelay+2*time.Second {
		t.Fatalf("Run took %v after the deadline; the child's open stdout blocked Wait", d)
	}
	pid := readPID(t, childPID)
	deadline := time.Now().Add(2 * time.Second)
	for alive(pid) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if alive(pid) {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		t.Fatalf("background child %d survived the timeout", pid)
	}
}

func TestRunKillsLeftoverBackgroundProcesses(t *testing.T) {
	dir := t.TempDir()
	childPID := filepath.Join(dir, "child.pid")
	// The child redirects its output, so the CLI exits normally while the
	// child keeps running in the same process group.
	stub := writeStub(t, `sleep 300 >/dev/null 2>&1 &
echo $! > `+childPID+`
echo '{"type":"result","result":"ok"}'
`)
	if _, err := NewCLIRunner(Options{Bin: stub}).Run(context.Background(), Request{Prompt: "x"}); err != nil {
		t.Fatal(err)
	}
	pid := readPID(t, childPID)
	deadline := time.Now().Add(2 * time.Second)
	for alive(pid) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if alive(pid) {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		t.Fatalf("leftover child %d still running after the task finished", pid)
	}
}

func TestRunCapsOutput(t *testing.T) {
	// Print just over the cap. head -c reads /dev/zero, so this is fast.
	stub := writeStub(t, "head -c "+strconv.Itoa(maxStdoutBytes+10)+" /dev/zero\n")
	_, err := NewCLIRunner(Options{Bin: stub}).Run(context.Background(), Request{Prompt: "x"})
	if err == nil || !strings.Contains(err.Error(), "exceeded") {
		t.Fatalf("err = %v, want an output-cap error", err)
	}
}

func TestCappedBuffer(t *testing.T) {
	b := &cappedBuffer{max: 5}
	n, err := b.Write([]byte("abc"))
	if n != 3 || err != nil {
		t.Fatal(n, err)
	}
	n, err = b.Write([]byte("defg"))
	if n != 4 || err != nil || b.String() != "abcde" || !b.truncated {
		t.Fatalf("n=%d err=%v buf=%q truncated=%v", n, err, b.String(), b.truncated)
	}
}
