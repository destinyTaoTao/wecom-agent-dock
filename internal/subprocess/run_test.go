package subprocess

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"testing"
	"time"
)

type readiness chan struct{}

func (r readiness) Write(p []byte) (int, error) {
	select {
	case r <- struct{}{}:
	default:
	}
	return len(p), nil
}

// A helper, like a Git transport, keeps the parent's stdout pipe open.
// A parent-only kill would block Wait until the pipe deadline expires.
func TestRunCancelsDescendants(t *testing.T) {
	const key = "DOCK_TEST_PROCESS_ROLE"
	spawn := func(role string) *exec.Cmd {
		cmd := exec.Command(os.Args[0], "-test.run=^TestRunCancelsDescendants$")
		cmd.Env = append(os.Environ(), key+"="+role)
		return cmd
	}
	switch os.Getenv(key) {
	case "parent":
		cmd := spawn("helper")
		cmd.Stdout = os.Stdout
		if err := cmd.Run(); err != nil {
			t.Fatal(err)
		}
		return
	case "helper":
		fmt.Println("ready")
		time.Sleep(10 * time.Second)
		return
	}

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := spawn("parent")
	ready := make(readiness, 1)
	cmd.Stdout = ready
	cmd.WaitDelay = 5 * time.Second
	done := make(chan error, 1)
	go func() { done <- Run(ctx, cmd) }()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("process stopped before starting helper: %v", err)
	case <-ctx.Done():
		t.Fatal("helper not ready")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("unexpected result: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("helper kept pipe open after cancellation")
	}
}

func TestCancelledCommandDoesNotStart(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	if !errors.Is(Run(ctx, cmd), context.Canceled) || cmd.Process != nil {
		t.Fatal("started a cancelled command")
	}
}
