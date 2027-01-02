package agent

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/subprocess"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

const maxCLIEventBytes = 32 << 20

var errOversizedEvent = errors.New("agent: CLI event exceeds 32 MiB, please narrow the query")

// ProcessSpec describes a single one-shot CLI invocation managed by RunProcessStream.
type ProcessSpec struct {
	Restricted      bool
	Binary          string
	Args            []string
	WorkDir         string
	Stdin           string
	DropEnv         []string
	ExtraEnv        map[string]string
	StaleErrorCheck func(parseErrMsg, stderr string) bool
	// Only used by protocols with an explicit terminal result event.
	resultExitGrace time.Duration
}

// CheckBinaryVersion resolves a CLI binary (unwrapping Windows .cmd shims) and
// runs `<binary> --version` with a short timeout.
func CheckBinaryVersion(ctx context.Context, name, binary string) CheckStatus {
	st := CheckStatus{Name: name, Binary: binary}
	exe, prefix, err := ResolveCommand(binary)
	if err != nil {
		st.hint = "未安装或无法定位，请检查 PATH 和程序路径"
		st.Error = err.Error()
		return st
	}
	st.Resolved = exe
	if len(prefix) > 0 {
		st.Resolved = exe + " " + strings.Join(prefix, " ")
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	args := append(append([]string{}, prefix...), "--version")
	cmd := exec.Command(exe, args...)
	cmd.Env = processEnv(false, nil, nil)
	var buf subprocess.Output
	cmd.Stdout, cmd.Stderr = &buf, &buf
	cmd.WaitDelay = 2 * time.Second
	err = subprocess.Run(cctx, cmd)
	out := sanitizeDiagnosticText(buf.String(), 512)
	if err != nil {
		st.hint = "无法执行 --version，请检查 CLI 安装和权限"
		st.Error = out
		if st.Error == "" {
			st.Error = err.Error()
		}
		return st
	}
	st.Available = true
	st.Version = out
	return st
}

// RunProcessStream runs a CLI process under a Job Object / process-group guard,
// feeds stdin, streams stdout to parseFn, handles cancellation cleanly, and
// classifies stale-session errors uniformly across all adapters.
func RunProcessStream(
	ctx context.Context,
	agentName string,
	isResume bool,
	spec ProcessSpec,
	parseFn func(stdout io.Reader) (*TurnResult, error),
) (*TurnResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	exe, prefix, err := ResolveCommand(spec.Binary)
	if err != nil {
		return nil, fmt.Errorf("%s binary not found (%s): %w", agentName, spec.Binary, err)
	}
	args := append(append([]string{}, prefix...), spec.Args...)
	cmd := exec.Command(exe, args...)
	if spec.WorkDir != "" {
		cmd.Dir = spec.WorkDir
	}
	cmd.Env = processEnv(spec.Restricted, spec.DropEnv, spec.ExtraEnv)
	if spec.Stdin != "" {
		cmd.Stdin = strings.NewReader(spec.Stdin)
	}
	cmd.WaitDelay = 2 * time.Second

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	var stderrBuf subprocess.Output
	var stderr io.ReadCloser
	if spec.resultExitGrace > 0 {
		// A descendant can inherit stderr alone. Drain it under the same
		// deadline as stdout, before Wait and its independent WaitDelay.
		stderr, err = cmd.StderrPipe()
		if err != nil {
			_ = stdout.Close()
			if writer, ok := cmd.Stdout.(io.Closer); ok {
				_ = writer.Close()
			}
			return nil, err
		}
	} else {
		cmd.Stderr = &stderrBuf
	}

	guard, err := subprocess.Start(cmd)
	if err != nil {
		return nil, fmt.Errorf("start %s: %w", agentName, err)
	}
	defer guard.Close()

	stop := context.AfterFunc(ctx, guard.Kill)
	defer stop()

	var copying sync.WaitGroup
	var stderrErr error
	if stderr != nil {
		copying.Go(func() { _, stderrErr = io.Copy(&stderrBuf, stderr) })
	}
	drain := func() {
		_, _ = io.Copy(io.Discard, stdout)
		copying.Wait()
	}
	closePipes := func() {
		_ = stdout.Close()
		if stderr != nil {
			_ = stderr.Close()
		}
	}
	res, parseErr := parseFn(stdout)
	grace := spec.resultExitGrace
	fatalFrame := errors.Is(parseErr, errOversizedEvent) || errors.Is(parseErr, errSessionMismatch)
	if fatalFrame {
		guard.Kill()
		if stderr != nil {
			closePipes()
		}
		grace = 0
	}
	waitErr, interrupted, forced := waitForResultExit(ctx, drain, closePipes, cmd.Wait, guard.KillAfterResult, grace)
	if waitErr == nil && !interrupted {
		waitErr = stderrErr
	}
	stop()
	if ctx.Err() != nil {
		return res, ctx.Err()
	}

	if fatalFrame {
		return res, parseErr
	}
	stderrStr := strings.TrimSpace(stderrBuf.String())
	isStale := func(msg string) bool {
		return isResume && !res.hasToolActivity() && spec.StaleErrorCheck != nil && spec.StaleErrorCheck(msg, stderrStr)
	}

	if parseErr != nil {
		rawParseErr := parseErr.Error()
		if (res == nil || res.Answer == "") && isStale(rawParseErr) {
			return nil, fmt.Errorf("%w: %s", ErrStaleSession, sanitizeDiagnosticText(rawParseErr, 400))
		}
		safeParseErr := sanitizeErrorMessage(parseErr)
		safeStderr := sanitizeDiagnosticText(stderrStr, 400)
		if safeStderr != "" && !strings.Contains(safeParseErr.Error(), safeStderr) {
			return res, fmt.Errorf("%w (stderr: %s)", safeParseErr, safeStderr)
		}
		return res, safeParseErr
	}
	if res == nil {
		res = &TurnResult{}
	}
	// A parent can exit successfully while a child keeps the pipes open.
	// Preserve an answer only for an explicit, successful terminal result.
	// Never turn a genuine CLI error into success just because a timer fired.
	if (interrupted && waitErr == nil) || (forced && subprocess.StoppedAfterResult(cmd.ProcessState)) {
		if !res.confirmedResult {
			return res, errors.New("CLI exit timed out without an explicit successful result")
		}
		res.ForcedExit = true
		return res, nil
	}
	if waitErr != nil {
		rawMsg := stderrStr
		if rawMsg == "" {
			rawMsg = waitErr.Error()
		}
		if res.Answer == "" && isStale(rawMsg) {
			return nil, fmt.Errorf("%w: %s", ErrStaleSession, sanitizeDiagnosticText(rawMsg, 400))
		}
		safeMsg := sanitizeDiagnosticText(rawMsg, 400)
		if safeMsg == "" {
			safeMsg = sanitizeDiagnosticText(waitErr.Error(), 400)
		}
		return res, fmt.Errorf("%s exited with error: %s", agentName, safeMsg)
	}
	if strings.TrimSpace(res.Answer) == "" {
		if stderrStr != "" {
			if isStale(stderrStr) {
				return nil, fmt.Errorf("%w: %s", ErrStaleSession, sanitizeDiagnosticText(stderrStr, 400))
			}
			safeStderr := sanitizeDiagnosticText(stderrStr, 400)
			if safeStderr != "" {
				return res, fmt.Errorf("%s returned empty answer: %s", agentName, safeStderr)
			}
		}
		return res, fmt.Errorf("%s returned empty answer", agentName)
	}
	return res, nil
}

// A CLI may send a terminal event but keep running, leaving even the
// pipe drains blocked. Bound both the drains and Wait, not model time.
func waitForResultExit(ctx context.Context, drain, closePipes func(), wait func() error, kill func() bool, grace time.Duration) (waitErr error, interrupted, forced bool) {
	if grace <= 0 {
		drain()
		return wait(), false, false
	}
	// Only the drain can need an explicit Close. Once Wait begins it
	// owns the pipes, even at the deadline.
	var mu sync.Mutex
	draining, finished := true, false
	// Cancellation must release inherited pipes even if the child has
	// moved out of the process group managed by the guard.
	shutdown, cancel := context.WithTimeout(ctx, grace)
	defer cancel()
	stop := context.AfterFunc(shutdown, func() {
		mu.Lock()
		defer mu.Unlock()
		if finished {
			return
		}
		// Stop writers before closing a potentially blocking pipe. A
		// descendant may release stdout in response to the kill itself.
		interrupted = draining
		forced = kill()
		if draining {
			closePipes()
		}
	})
	drain()
	mu.Lock()
	draining = false
	mu.Unlock()
	waitErr = wait()
	mu.Lock()
	finished = true
	mu.Unlock()
	stop()
	return waitErr, interrupted, forced
}

type sanitizedError struct {
	msg   string
	cause error
}

func (e *sanitizedError) Error() string { return e.msg }
func (e *sanitizedError) Unwrap() error { return e.cause }

func sanitizeErrorMessage(err error) error {
	if err == nil {
		return nil
	}
	raw := err.Error()
	cleaned := wecom.RedactSecrets(raw)
	if cleaned == raw {
		return err
	}
	return &sanitizedError{msg: cleaned, cause: err}
}

// sanitizeDiagnosticText redacts secrets across the full diagnostic string BEFORE
// taking a valid UTF-8 bounded tail snippet so long payloads cannot lose their
// BEGIN marker before redaction.
func sanitizeDiagnosticText(raw string, maxBytes int) string {
	cleaned := strings.TrimSpace(wecom.RedactSecrets(raw))
	if cleaned == "" || maxBytes <= 0 || len(cleaned) <= maxBytes {
		return cleaned
	}
	start := len(cleaned) - maxBytes
	for start < len(cleaned) && !utf8.RuneStart(cleaned[start]) {
		start++
	}
	return strings.TrimSpace(cleaned[start:])
}

// ReadJSONLines accepts large JSONL tool events, but caps a single frame to
// bound allocations if the CLI forgets newlines. Callbacks must copy retained
// bytes because the reader may reuse its buffer for the next event.
func ReadJSONLines(r io.Reader, onLine func([]byte) bool) error {
	return readJSONLines(r, maxCLIEventBytes, onLine)
}

func readJSONLines(r io.Reader, limit int, onLine func([]byte) bool) error {
	br := bufio.NewReaderSize(r, 64*1024)
	var partial []byte
	for {
		part, err := br.ReadSlice('\n')
		if len(part) > limit-len(partial) {
			return errOversizedEvent
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			partial = append(partial, part...)
			continue
		}
		if len(partial) > 0 {
			part = append(partial, part...)
			partial = nil
		}
		line := bytes.TrimSpace(part)
		if len(line) > 0 && line[0] == '{' && onLine(line) {
			return nil
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}
