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

	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

const (
	maxDiagnosticBytes = 128 << 10
	maxCLIEventBytes   = 32 << 20
)

var errOversizedEvent = errors.New("agent: CLI event exceeds 32 MiB, please narrow the query")

// Never keep an unbounded stderr history for long-running CLI processes.
// Drop the complete diagnostic on overflow, as a cut can split a secret.
type diagnosticBuffer struct {
	mu       sync.Mutex
	data     []byte
	overflow bool
}

func (w *diagnosticBuffer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.overflow {
		if len(p) > maxDiagnosticBytes-len(w.data) {
			w.overflow = true
			w.data = nil
		} else {
			w.data = append(w.data, p...)
		}
	}
	return len(p), nil
}
func (w *diagnosticBuffer) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.overflow {
		return "[oversized CLI diagnostic omitted]"
	}
	return string(w.data)
}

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
}

// CheckBinaryVersion resolves a CLI binary (unwrapping Windows .cmd shims) and
// runs `<binary> --version` with a short timeout.
func CheckBinaryVersion(ctx context.Context, name, binary string) CheckStatus {
	st := CheckStatus{Name: name, Binary: binary}
	exe, prefix, err := ResolveCommand(binary)
	if err != nil {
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
	prepareCmd(cmd)
	var buf diagnosticBuffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	cmd.WaitDelay = 2 * time.Second
	guard, err := startWithGuard(cmd)
	if err != nil {
		st.Error = err.Error()
		return st
	}
	defer guard.Close()
	stop := context.AfterFunc(cctx, guard.Kill)
	err = cmd.Wait()
	stop()
	out := sanitizeDiagnosticText(buf.String(), 512)
	if err != nil {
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

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	var stderrBuf diagnosticBuffer
	cmd.Stderr = &stderrBuf

	guard, err := startWithGuard(cmd)
	if err != nil {
		return nil, fmt.Errorf("start %s: %w", agentName, err)
	}
	defer guard.Close()

	stop := context.AfterFunc(ctx, guard.Kill)
	defer stop()

	res, parseErr := parseFn(stdout)
	if errors.Is(parseErr, errOversizedEvent) {
		guard.Kill()
	}
	// Drain trailing diagnostics even when the parser stops at a result event.
	_, _ = io.Copy(io.Discard, stdout)
	// A CLI may emit its result and then hang during shutdown.
	waitErr := cmd.Wait()
	stop()
	if ctx.Err() != nil {
		return res, ctx.Err()
	}

	if errors.Is(parseErr, errOversizedEvent) {
		return res, parseErr
	}
	stderrStr := strings.TrimSpace(stderrBuf.String())
	isStale := func(msg string) bool {
		return isResume && spec.StaleErrorCheck != nil && spec.StaleErrorCheck(msg, stderrStr)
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
				return nil, fmt.Errorf("%s returned empty answer: %s", agentName, safeStderr)
			}
		}
		return nil, fmt.Errorf("%s returned empty answer", agentName)
	}
	return res, nil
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
