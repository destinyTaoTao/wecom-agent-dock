//go:build windows

package subprocess

import (
	"os"
	"os/exec"
	"strconv"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

const createNoWindow uint32 = 0x08000000

func prepareCmd(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.HideWindow = true
	cmd.SysProcAttr.CreationFlags |= createNoWindow | syscall.CREATE_NEW_PROCESS_GROUP
}

type Guard struct {
	mu     sync.Mutex
	job    windows.Handle
	pid    int
	closed bool
}

// Start starts cmd and binds its process tree to a Windows Job Object
// configured with JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE so cancellation or timeout
// atomically terminates all child/grandchild processes.
func Start(cmd *exec.Cmd) (*Guard, error) {
	prepareCmd(cmd)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	g := &Guard{pid: cmd.Process.Pid}
	if job, err := attachToKillOnCloseJob(cmd.Process.Pid); err == nil {
		g.job = job
	}
	return g, nil
}

func attachToKillOnCloseJob(pid int) (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, err
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
		BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
			LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE,
		},
	}
	if _, err := windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	); err != nil {
		_ = windows.CloseHandle(job)
		return 0, err
	}
	proc, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		_ = windows.CloseHandle(job)
		return 0, err
	}
	defer windows.CloseHandle(proc)

	if err := windows.AssignProcessToJobObject(job, proc); err != nil {
		_ = windows.CloseHandle(job)
		return 0, err
	}
	return job, nil
}

// Kill forcefully terminates the entire child process tree.
func (g *Guard) Kill() {
	g.terminate(1)
}

// A distinct exit status lets the caller distinguish shutdown cleanup from
// a CLI which already exited unsuccessfully but left a child holding stdout.
const resultStopCode = 0x444F434B

func (g *Guard) KillAfterResult() bool { return g.terminate(resultStopCode) }

func StoppedAfterResult(state *os.ProcessState) bool {
	return state != nil && state.ExitCode() == resultStopCode
}

func (g *Guard) terminate(code uint32) bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return false
	}
	g.closed = true
	job := g.job
	g.job = 0
	pid := g.pid
	g.mu.Unlock()

	if job != 0 {
		err := windows.TerminateJobObject(job, code)
		_ = windows.CloseHandle(job)
		return err == nil
	}
	if pid > 0 {
		tk := exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(pid))
		tk.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
		if err := tk.Run(); err != nil {
			if p, findErr := os.FindProcess(pid); findErr == nil {
				_ = p.Kill()
			}
		}
	}
	// taskkill has no attributable exit code. Fail closed.
	return false
}

// Close releases the job object handle after normal process exit.
func (g *Guard) Close() {
	if g == nil {
		return
	}
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return
	}
	g.closed = true
	job := g.job
	g.job = 0
	g.mu.Unlock()
	if job != 0 {
		_ = windows.CloseHandle(job)
	}
}
