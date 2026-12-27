//go:build windows

package agent

import (
	"errors"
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

type processGuard struct {
	mu     sync.Mutex
	job    windows.Handle
	pid    int
	closed bool
}

// startWithGuard starts cmd and binds its process tree to a Windows Job Object
// configured with JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE so cancellation or timeout
// atomically terminates all child/grandchild processes.
func startWithGuard(cmd *exec.Cmd) (*processGuard, error) {
	prepareCmd(cmd)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	g := &processGuard{pid: cmd.Process.Pid}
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
	job := g.job
	g.job = 0
	pid := g.pid
	g.mu.Unlock()

	if job != 0 {
		_ = windows.TerminateJobObject(job, 1)
		_ = windows.CloseHandle(job)
		return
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
}

// Close releases the job object handle after normal process exit.
func (g *processGuard) Close() {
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

func isProcessGoneErr(err error) bool {
	return errors.Is(err, os.ErrProcessDone)
}

// Codex on Windows uses the OS account's known folder even when a caller
// supplies a different USERPROFILE for its child process.
func systemProfile() string {
	dir, _ := windows.KnownFolderPath(windows.FOLDERID_Profile, 0)
	return dir
}
