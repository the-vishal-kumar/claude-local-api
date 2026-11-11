package claude

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// Runner executes a [Request] and returns its [Result].
//
// It is an interface so that callers (such as the HTTP server) can be
// unit-tested against a fake implementation without invoking the real CLI.
type Runner interface {
	Run(ctx context.Context, req Request) (*Result, error)
}

// Streamer is an optional extension of [Runner] for runners that can report
// the agent's progress as it happens. The HTTP server uses it for requests
// that set "stream": true.
type Streamer interface {
	Stream(ctx context.Context, req Request, emit func(event []byte) error) (*Result, error)
}

// ErrEmptyPrompt is returned by [CLIRunner.Run] when a request has no prompt.
var ErrEmptyPrompt = errors.New("claude: prompt must not be empty")

// Options configures a [CLIRunner].
type Options struct {
	// Bin is the name or path of the Claude Code executable.
	Bin string

	// DefaultCWD is used when a request does not set CWD.
	DefaultCWD string

	// DefaultAllowedTools is used when a request does not set AllowedTools.
	DefaultAllowedTools string

	// DefaultPermissionMode is used when a request does not set
	// PermissionMode.
	DefaultPermissionMode string

	// ExtraArgs are appended verbatim to every invocation.
	ExtraArgs []string

	// ForceSubscription removes API-key environment variables from the child
	// process so usage is billed against the Claude subscription.
	ForceSubscription bool
}

// CLIRunner runs tasks by invoking the Claude Code CLI in headless mode.
type CLIRunner struct {
	opts Options
}

// NewCLIRunner returns a CLIRunner configured with opts.
func NewCLIRunner(opts Options) *CLIRunner {
	return &CLIRunner{opts: opts}
}

// Compile-time assertions that *CLIRunner satisfies Runner and Streamer.
var (
	_ Runner   = (*CLIRunner)(nil)
	_ Streamer = (*CLIRunner)(nil)
)

// Output caps. The CLI's JSON envelope is small; these only stop a
// misbehaving binary from growing the server's memory without bound.
const (
	maxStdoutBytes = 32 << 20 // 32 MiB
	maxStderrBytes = 64 << 10 // 64 KiB, kept for error messages
	maxEventBytes  = 16 << 20 // largest single stream-json line
)

// waitDelay bounds how long Run waits for the CLI's output pipes to close
// after the process exits or is killed. A tool the agent started in the
// background can inherit stdout; without this, Wait would block until that
// tool exits on its own.
const waitDelay = 2 * time.Second

// Run executes req and returns the parsed result.
//
// The supplied context bounds the lifetime of the CLI process: cancelling it
// (a timeout or a client disconnect) kills the CLI and every process it
// started. The CLI emits a JSON result on stdout even for some non-zero exits,
// so Run parses stdout before treating a non-zero exit as fatal.
func (r *CLIRunner) Run(ctx context.Context, req Request) (*Result, error) {
	if strings.TrimSpace(req.Prompt) == "" {
		return nil, ErrEmptyPrompt
	}

	stdout := &cappedBuffer{max: maxStdoutBytes}
	stderr := &cappedBuffer{max: maxStderrBytes}
	cmd := r.command(ctx, req, "json")
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	runErr := r.runCmd(cmd)

	// Report context errors first so timeouts and cancellations surface
	// clearly regardless of how the process happened to exit.
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, fmt.Errorf("claude: task aborted: %w", ctxErr)
	}
	if stdout.truncated {
		return nil, fmt.Errorf("claude: cli output exceeded %d bytes", maxStdoutBytes)
	}

	if stdout.Len() > 0 {
		var res Result
		if err := json.Unmarshal(stdout.Bytes(), &res); err == nil {
			return &res, nil
		}
	}

	if runErr != nil {
		return nil, fmt.Errorf("claude: cli failed: %w: %s", runErr, strings.TrimSpace(stderr.String()))
	}
	return nil, fmt.Errorf("claude: could not parse cli output: %s", truncate(strings.TrimSpace(stdout.String()), 512))
}

// Stream runs req with --output-format=stream-json and calls emit with each
// event line (one JSON object, no trailing newline) as the CLI prints it. It
// returns the final result event. If emit returns an error (the client went
// away), the CLI is killed and Stream returns that error.
func (r *CLIRunner) Stream(ctx context.Context, req Request, emit func(event []byte) error) (*Result, error) {
	if strings.TrimSpace(req.Prompt) == "" {
		return nil, ErrEmptyPrompt
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	stderr := &cappedBuffer{max: maxStderrBytes}
	cmd := r.command(ctx, req, "stream-json")
	cmd.Stderr = stderr
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("claude: stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("claude: start: %w", err)
	}

	var (
		res     *Result
		emitErr error
	)
	sc := bufio.NewScanner(pipe)
	sc.Buffer(make([]byte, 0, 64<<10), maxEventBytes)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var probe struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(line, &probe) == nil && probe.Type == "result" {
			var rr Result
			if json.Unmarshal(line, &rr) == nil {
				res = &rr
			}
		}
		if emitErr = emit(line); emitErr != nil {
			cancel()
			break
		}
	}
	scanErr := sc.Err()
	if emitErr != nil || scanErr != nil {
		// Stop reading: kill the CLI so Wait doesn't block on a full pipe.
		cancel()
	}
	waitErr := cmd.Wait()
	killGroup(cmd)

	switch {
	case emitErr != nil:
		return nil, fmt.Errorf("claude: stream aborted: %w", emitErr)
	case ctx.Err() != nil && res == nil:
		return nil, fmt.Errorf("claude: task aborted: %w", context.Cause(ctx))
	case scanErr != nil:
		return nil, fmt.Errorf("claude: reading stream: %w", scanErr)
	case res != nil:
		return res, nil
	case waitErr != nil:
		return nil, fmt.Errorf("claude: cli failed: %w: %s", waitErr, strings.TrimSpace(stderr.String()))
	default:
		return nil, errors.New("claude: stream ended without a result event")
	}
}

// command builds the exec.Cmd for req with the given output format. The
// child runs in its own process group so a cancel can kill the whole tree.
func (r *CLIRunner) command(ctx context.Context, req Request, format string) *exec.Cmd {
	args := r.buildArgs(req)
	if format != "json" {
		// buildArgs always starts with "-p", "--output-format=json".
		args[1] = "--output-format=" + format
		if format == "stream-json" {
			// The CLI requires --verbose for stream-json in print mode.
			args = append(args[:2], append([]string{"--verbose"}, args[2:]...)...)
		}
	}
	cmd := exec.CommandContext(ctx, r.opts.Bin, args...)
	cmd.Dir = r.cwd(req)
	cmd.Env = r.env()
	cmd.WaitDelay = waitDelay
	configureProcessGroup(cmd)
	return cmd
}

// runCmd runs cmd to completion, then kills anything the agent left running
// in its process group (for example a server it started with "&").
func (r *CLIRunner) runCmd(cmd *exec.Cmd) error {
	err := cmd.Run()
	killGroup(cmd)
	return err
}

// cappedBuffer is an io.Writer that keeps at most max bytes and records
// whether it had to drop any. It never returns an error, so the child process
// is not killed by a broken pipe when it writes too much.
//
// The bytes.Buffer is a named field, not embedded: an embedded Buffer would
// promote ReadFrom, and io.Copy (which exec uses) would call it and bypass
// the cap entirely.
type cappedBuffer struct {
	buf       bytes.Buffer
	max       int
	truncated bool
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if room := b.max - b.buf.Len(); room < len(p) {
		b.truncated = true
		if room <= 0 {
			return n, nil
		}
		p = p[:room]
	}
	_, _ = b.buf.Write(p)
	return n, nil
}

func (b *cappedBuffer) Len() int       { return b.buf.Len() }
func (b *cappedBuffer) Bytes() []byte  { return b.buf.Bytes() }
func (b *cappedBuffer) String() string { return b.buf.String() }

// truncate shortens s to at most n bytes for error messages.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// buildArgs assembles the CLI argument vector for req. It is separated from
// Run so that it can be unit-tested in isolation.
func (r *CLIRunner) buildArgs(req Request) []string {
	tools := req.AllowedTools
	if tools == "" {
		tools = r.opts.DefaultAllowedTools
	}
	mode := req.PermissionMode
	if mode == "" {
		mode = r.opts.DefaultPermissionMode
	}

	// Every value-bearing flag is passed as one "--flag=value" element. The
	// CLI's parser treats a separate value that starts with "-" as the next
	// option when the flag's value is optional (--resume [value]), so
	// "--resume" "--dangerously-skip-permissions" would switch every check
	// off. In the "=" form the value is always data.
	args := []string{"-p", "--output-format=json"}
	if tools != "" {
		args = append(args, "--allowedTools="+tools)
	}
	if mode != "" {
		args = append(args, "--permission-mode="+mode)
	}
	if req.SessionID != "" {
		args = append(args, "--resume="+req.SessionID)
	}

	// Per-request CLI knobs. Each is gated on a non-empty value so requests
	// that set none of them produce the minimal argument vector.
	if req.Model != "" {
		args = append(args, "--model="+req.Model)
	}
	if req.Effort != "" {
		args = append(args, "--effort="+req.Effort)
	}
	if req.MaxBudgetUSD > 0 {
		args = append(args, "--max-budget-usd="+strconv.FormatFloat(req.MaxBudgetUSD, 'f', -1, 64))
	}
	for _, d := range req.AddDirs {
		if d != "" {
			args = append(args, "--add-dir="+d)
		}
	}
	if len(req.JSONSchema) > 0 {
		args = append(args, "--json-schema="+string(req.JSONSchema))
	}
	if sys := composeSystemPrompt(req); sys != "" {
		args = append(args, "--append-system-prompt="+sys)
	}

	// The prompt goes last, after "--", so a prompt that starts with "-" is
	// always text and never parsed as a CLI option.
	args = append(args, r.opts.ExtraArgs...)
	return append(args, "--", req.Prompt)
}

// composeSystemPrompt builds the text appended via --append-system-prompt from
// (1) an input-file manifest, (2) a content-format instruction, and (3) the
// outputs/ deliverable convention. It returns "" when none apply, so legacy
// requests get no --append-system-prompt flag. The text is deterministic.
func composeSystemPrompt(req Request) string {
	var b strings.Builder
	if len(req.StagedInputs) > 0 {
		b.WriteString("The following input files have been placed in your working directory; read them as needed:\n")
		for _, p := range req.StagedInputs {
			b.WriteString("- ")
			b.WriteString(p)
			b.WriteString("\n")
		}
		b.WriteString("\n")
	}
	if instr := contentFormatInstruction(req.ContentFormat, len(req.JSONSchema) > 0); instr != "" {
		b.WriteString(instr)
		b.WriteString("\n\n")
	}
	if req.Output.ReturnAll || len(req.Output.Globs) > 0 {
		b.WriteString("If you produce any files to return to the caller (images, PDFs, archives, data, etc.), " +
			"write them into the \"outputs/\" subdirectory of your working directory, creating it if needed. " +
			"Write deliverables only there.\n")
	}
	return strings.TrimSpace(b.String())
}

// contentFormatInstruction returns a directive for the requested textual format,
// or "" for an unknown/empty format. When a JSON schema is in play, the json
// format is left to the schema to avoid a conflicting instruction.
func contentFormatInstruction(format string, hasSchema bool) string {
	switch format {
	case "markdown":
		return "Format your final answer as GitHub-Flavored Markdown."
	case "html":
		return "Format your final answer as a single, self-contained, valid HTML document."
	case "csv":
		return "Format your final answer as CSV (comma-separated values) and nothing else."
	case "text":
		return "Format your final answer as plain text with no markup."
	case "json":
		if hasSchema {
			return ""
		}
		return "Your final answer must be a single valid JSON document and nothing else."
	default:
		return ""
	}
}

// cwd returns the working directory for req, falling back to the default.
func (r *CLIRunner) cwd(req Request) string {
	if req.CWD != "" {
		return req.CWD
	}
	return r.opts.DefaultCWD
}

// serverOnlyEnv are variables the service itself reads that the agent has no
// use for. The bearer token in particular must not reach a process that runs
// model-chosen shell commands.
var serverOnlyEnv = []string{"CLAUDE_API_TOKEN"}

// meteredKeyEnv are API-key variables that override the subscription login.
var meteredKeyEnv = []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_API_KEY"}

// env returns the environment for the child process: the parent environment
// minus the service's own secrets and, when ForceSubscription is set, minus
// metered API-key variables so the task cannot accidentally bill a metered
// key. The subscription token (CLAUDE_CODE_OAUTH_TOKEN) is deliberately
// preserved so headless subscription auth still works.
func (r *CLIRunner) env() []string {
	stripped := map[string]bool{}
	for _, k := range serverOnlyEnv {
		stripped[k] = true
	}
	if r.opts.ForceSubscription {
		for _, k := range meteredKeyEnv {
			stripped[k] = true
		}
	}
	parent := os.Environ()
	out := make([]string, 0, len(parent))
	for _, kv := range parent {
		key, _, _ := strings.Cut(kv, "=")
		if stripped[key] {
			continue
		}
		out = append(out, kv)
	}
	return out
}
