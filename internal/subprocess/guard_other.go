//go:build !windows

package subprocess

import (
	"os"
	"os/exec"
	"sync"
	"syscall"
)

func prepareCmd(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

type Guard struct {
	mu     sync.Mutex
	pid    int
	closed bool
}

func Start(cmd *exec.Cmd) (*Guard, error) {
	prepareCmd(cmd)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &Guard{pid: cmd.Process.Pid}, nil
}

func (g *Guard) Kill() {
	if g == nil {
		return
	}
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return
	}
	g.closed = true
	pid := g.pid
	g.mu.Unlock()
	if pid > 0 {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}
}

// A process group kill cannot distinguish a prior external SIGKILL of
// the leader. Preserve nonzero exits on platforms without a unique code.
func (g *Guard) KillAfterResult() bool {
	g.Kill()
	return false
}

func StoppedAfterResult(_ *os.ProcessState) bool { return false }

func (g *Guard) Close() {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.closed = true
	g.mu.Unlock()
}
