//go:build !windows

package agent

import (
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

type processGuard struct {
	mu     sync.Mutex
	pid    int
	closed bool
}

func startWithGuard(cmd *exec.Cmd) (*processGuard, error) {
	prepareCmd(cmd)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &processGuard{pid: cmd.Process.Pid}, nil
}

func (g *processGuard) Kill() {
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

func (g *processGuard) Close() {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.closed = true
	g.mu.Unlock()
}

func systemProfile() string { return "" }
