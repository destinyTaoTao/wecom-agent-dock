package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/subprocess"
)

func TestCleanResultExitWinsConcurrentDeadline(t *testing.T) {
	// Model a normal exit whose successful status is already determined
	// while the deadline callback wins the race to run before timer.Stop.
	// Use virtual time so the timer cannot fire before stdout reaches EOF.
	synctest.Test(t, func(t *testing.T) {
		closed := false
		callback := make(chan struct{})
		waitErr, interrupted, _ := waitForResultExit(t.Context(), func() {}, func() { closed = true }, func() error {
			<-callback
			return nil
		}, func() bool {
			close(callback)
			// A Windows Job Object can accept termination even after
			// the parent process has exited with status zero.
			return true
		}, time.Second)
		if waitErr != nil || interrupted {
			t.Errorf("normal zero exit classified as timed out: wait=%v interrupted=%v", waitErr, interrupted)
		}
		if closed {
			t.Error("timer attempted to close pipes after Wait began")
		}
	})
}

func TestCancelledResultDrainClosesInheritedPipesImmediately(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		closed := make(chan struct{})
		start := time.Now()
		waitForResultExit(ctx, func() {
			cancel()
			<-closed
		}, func() { close(closed) }, func() error { return nil }, func() bool { return false }, time.Minute)
		if time.Since(start) != 0 {
			t.Error("cancellation waited for the shutdown deadline")
		}
	})
}

const resultExitScenario = "DOCK_SYNTHETIC_EXIT_SCENARIO"

func TestResultExitTerminatesStderrHolder(t *testing.T) {
	// Observe the writer from a pipe that the shutdown code cannot close.
	// EOF proves the child released its copy after the leader exited.
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	cmd := exec.Command(os.Args[0], "-test.run=^TestOneShotResultExitGrace$")
	cmd.Env = append(os.Environ(), resultExitScenario+"=stderr-confirmed")
	cmd.Stderr = writer
	guard, err := subprocess.Start(cmd)
	_ = writer.Close()
	if err != nil {
		t.Fatal(err)
	}
	defer guard.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	guard.KillAfterResult()
	done := make(chan error, 1)
	go func() {
		_, err := io.Copy(io.Discard, reader)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("child still owns stderr after process-tree cleanup")
	}
}

func TestOneShotResultExitGrace(t *testing.T) {
	if mode := os.Getenv(resultExitScenario); mode != "" {
		switch mode {
		case "hold":
			time.Sleep(4 * time.Second)
			os.Exit(0)
		case "flood":
			// Exceed the pipe capacity before the parser receives its result.
			fmt.Fprint(os.Stderr, strings.Repeat("diagnostic", 1<<17))
			fmt.Println(`{"type":"result","subtype":"success","is_error":false,"result":"complete"}`)
			os.Exit(5)
		case "ambiguous", "held-ambiguous", "stderr-ambiguous", "normal-legacy":
			fmt.Println(`{"type":"result","result":"unfinished"}`)
		case "failure":
			fmt.Println(`{"type":"result","subtype":"error_during_execution","is_error":true,"result":"failed"}`)
		default:
			fmt.Println(`{"type":"result","subtype":"success","is_error":false,"result":"complete"}`)
		}
		if mode == "normal-legacy" || mode == "normal-confirmed" {
			os.Exit(0)
		}
		if mode == "confirmed-closed" {
			// Exercise timeout inside Wait after both pipes reach EOF.
			_ = os.Stdout.Close()
			_ = os.Stderr.Close()
		}
		if mode == "nonzero" || strings.HasPrefix(mode, "held-") || strings.HasPrefix(mode, "stderr-") {
			// A child holds the output pipe beyond the grace period. The
			// original command's own failed exit must still take precedence.
			if err := os.Setenv(resultExitScenario, "hold"); err != nil {
				os.Exit(2)
			}
			child := exec.Command(os.Args[0], "-test.run=^TestOneShotResultExitGrace$")
			if strings.HasPrefix(mode, "stderr-") {
				child.Stderr = os.Stderr
			} else {
				child.Stdout = os.Stdout
			}
			if err := child.Start(); err != nil {
				os.Exit(3)
			}
			if mode == "nonzero" || mode == "stderr-nonzero" {
				os.Exit(4)
			}
			os.Exit(0)
		}
		time.Sleep(4 * time.Second)
		os.Exit(0)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{
		"normal-legacy", "normal-confirmed", "confirmed", "confirmed-closed", "ambiguous", "failure", "nonzero",
		"held-confirmed", "held-ambiguous", "cancel",
		"stderr-confirmed", "stderr-ambiguous", "stderr-nonzero", "stderr-cancel", "flood",
	} {
		t.Run(mode, func(t *testing.T) {
			grace := 300 * time.Millisecond
			if mode == "stderr-confirmed" {
				// Longer than exec.Cmd.WaitDelay, shorter than the held pipe.
				grace = 2500 * time.Millisecond
			}
			ctx, cancel := context.WithTimeout(t.Context(), grace+2*time.Second)
			defer cancel()
			res, err := RunProcessStream(ctx, "claude", false, ProcessSpec{
				Binary: exe, Args: []string{"-test.run=^TestOneShotResultExitGrace$"},
				ExtraEnv: map[string]string{resultExitScenario: mode}, resultExitGrace: grace,
			}, func(r io.Reader) (*TurnResult, error) {
				res, err := parseClaudeStreamJSON(r, "", nil)
				if mode == "cancel" {
					cancel()
				} else if mode == "stderr-cancel" {
					// The parent is gone. Only the child still owns stderr.
					_, _ = io.Copy(io.Discard, r)
					cancel()
				}
				return res, err
			})
			if errors.Is(err, context.DeadlineExceeded) {
				t.Fatal("CLI did not release its pipes after the terminal event")
			}
			switch mode {
			case "normal-legacy", "normal-confirmed":
				if err != nil || res == nil || res.Answer == "" || res.ForcedExit {
					t.Fatalf("normal exit must preserve answer without a warning: %+v, %v", res, err)
				}
			case "confirmed", "confirmed-closed", "held-confirmed", "stderr-confirmed":
				if (mode == "confirmed" || mode == "confirmed-closed") && runtime.GOOS != "windows" {
					if err == nil || (res != nil && res.ForcedExit) {
						t.Fatal("an unattributable SIGKILL was incorrectly classified as success")
					}
					return
				}
				if err != nil || res == nil || res.Answer != "complete" || !res.ForcedExit {
					t.Fatal("confirmed result lost after blocked shutdown", err)
				}
			case "stderr-ambiguous":
				if err == nil || !strings.Contains(err.Error(), "without an explicit successful result") {
					t.Fatal("stderr timeout should reject an unconfirmed answer", err)
				}
			case "flood":
				if err == nil || !strings.Contains(err.Error(), "oversized CLI diagnostic omitted") {
					t.Fatal("stderr should be drained concurrently with the usual retention limit", err)
				}
			case "cancel", "stderr-cancel":
				if !errors.Is(err, context.Canceled) {
					t.Fatal("cancelled turn reported as successful")
				}
			case "nonzero", "stderr-nonzero":
				if err == nil || !strings.Contains(err.Error(), "exit status 4") {
					t.Fatal("lost the original CLI exit code", err)
				}
			default:
				if err == nil {
					t.Fatal("reported an unconfirmed or failed turn as a success")
				}
			}
		})
	}
}
