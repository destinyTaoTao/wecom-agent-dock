// Package subprocess contains the shared process-tree and output limits for
// CLI adapters, read-only query tools and managed Git operations.
package subprocess

import (
	"context"
	"os/exec"
	"sync"
)

// Run owns the process tree of a non-streaming command. Pass an exec.Command
// so cancellation is handled by the guard rather than only killing the parent.
func Run(ctx context.Context, cmd *exec.Cmd) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	guard, err := Start(cmd)
	if err != nil {
		return err
	}
	defer guard.Close()
	killed := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(killed)
		guard.Kill()
	})
	err = cmd.Wait()
	if !stop() {
		<-killed
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

const maxDiagnosticBytes = 128 << 10

// Output drains pipes even after the retention limit is reached.
// Never keep an unbounded stderr history for long-running CLI processes.
// Drop the complete diagnostic on overflow, as a cut can split a secret.
type Output struct {
	mu       sync.Mutex
	data     []byte
	overflow bool
}

func (w *Output) Write(p []byte) (int, error) {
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

func (w *Output) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.overflow {
		return "[oversized CLI diagnostic omitted]"
	}
	return string(w.data)
}

func (w *Output) Overflow() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.overflow
}
