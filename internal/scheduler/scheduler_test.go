package scheduler

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSerialTasksWaitWithoutReservingGlobalCapacity(t *testing.T) {
	s := New(Options{MaxGlobal: 2, MaxPerGroup: 2})
	defer s.Close()
	first := make(chan struct{})
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	opts := SubmitOptions{QueueTimeout: 2 * time.Second, SerializeInChat: true}
	done := make(chan error, 2)
	go func() {
		done <- s.SubmitWithOptions(t.Context(), "one", "alice", false, opts, nil, func(context.Context) {
			close(first)
			<-release
		})
	}()
	select {
	case <-first:
	case <-time.After(3 * time.Second):
		t.Fatal("first task failed to start")
	}
	queued := make(chan int, 1)
	go func() {
		done <- s.SubmitWithOptions(t.Context(), "one", "bob", false, opts, func(pos int) {
			queued <- pos
		}, func(context.Context) {
			select {
			case <-release:
			default:
				t.Error("two serialized tasks overlapped")
			}
		})
	}()
	select {
	case pos := <-queued:
		if pos < 1 {
			t.Fatal("second serialized task did not queue")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("second task was not admitted")
	}
	for _, chat := range []string{"two", "one"} {
		other := opts
		other.SerializeInChat = chat == "two"
		err := s.SubmitWithOptions(t.Context(), chat, "carol", false, other, nil, func(context.Context) {
			if st := s.Stats("one"); st.QueuedInChat != 1 || st.ActiveGlobal != 2 {
				t.Errorf("unexpected reservations: %+v", st)
			}
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	unblock()
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}

func TestSameUserSerialDifferentUsersParallel(t *testing.T) {
	sched := New(Options{MaxGlobal: 4, MaxPerGroup: 3, MaxQueuePerUser: 3, RateLimitPerMin: 20})
	defer sched.Close()

	// 1. Cross-user parallelism in the same group
	var active atomic.Int32
	var maxActive atomic.Int32
	var wg sync.WaitGroup
	for _, u := range []string{"alice", "bob", "charlie"} {
		wg.Add(1)
		go func(user string) {
			defer wg.Done()
			_ = sched.Submit(context.Background(), "chat-1", user, false, nil, func(ctx context.Context) {
				cur := active.Add(1)
				for {
					prev := maxActive.Load()
					if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
						break
					}
				}
				time.Sleep(80 * time.Millisecond)
				active.Add(-1)
			})
		}(u)
	}
	wg.Wait()
	if maxActive.Load() < 2 {
		t.Fatalf("expected parallel execution across users, maxActive=%d", maxActive.Load())
	}

	// 2. Same user FIFO serialization
	var mu sync.Mutex
	var order []int
	started1 := make(chan struct{})
	wg.Add(2)
	go func() {
		defer wg.Done()
		_ = sched.Submit(context.Background(), "chat-1", "alice", false, nil, func(ctx context.Context) {
			close(started1)
			time.Sleep(60 * time.Millisecond)
			mu.Lock()
			order = append(order, 1)
			mu.Unlock()
		})
	}()
	<-started1
	go func() {
		defer wg.Done()
		_ = sched.Submit(context.Background(), "chat-1", "alice", false, nil, func(ctx context.Context) {
			mu.Lock()
			order = append(order, 2)
			mu.Unlock()
		})
	}()
	wg.Wait()
	if len(order) != 2 || order[0] != 1 || order[1] != 2 {
		t.Fatalf("expected strict FIFO [1 2], got %v", order)
	}
}

func TestCancelUserStopsActiveAndQueued(t *testing.T) {
	sched := New(Options{MaxGlobal: 2, MaxPerGroup: 2, MaxQueuePerUser: 3, RateLimitPerMin: 20})
	defer sched.Close()

	started := make(chan struct{})
	errCh := make(chan error, 2)
	go func() {
		errCh <- sched.Submit(context.Background(), "chat-1", "u1", false, nil, func(ctx context.Context) {
			close(started)
			<-ctx.Done()
		})
	}()
	<-started
	go func() {
		errCh <- sched.Submit(context.Background(), "chat-1", "u1", false, nil, func(ctx context.Context) {
			time.Sleep(time.Second)
		})
	}()
	time.Sleep(30 * time.Millisecond)

	stopped := sched.CancelUser("chat-1", "u1")
	if stopped != 2 {
		t.Fatalf("expected 2 cancelled tasks, got %d", stopped)
	}
	for i := 0; i < 2; i++ {
		select {
		case err := <-errCh:
			if err == nil {
				t.Fatalf("expected cancellation error on task %d", i)
			}
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for cancelled task")
		}
	}
}

func TestHighConcurrencyStress40Goroutines(t *testing.T) {
	sched := New(Options{MaxGlobal: 4, MaxPerGroup: 3, MaxQueuePerUser: 5, RateLimitPerMin: 100})
	defer sched.Close()

	var completed atomic.Int32
	var active atomic.Int32
	var maxObserved atomic.Int32
	var wg sync.WaitGroup

	for i := 0; i < 40; i++ {
		wg.Add(1)
		chat := "chat-A"
		if i%2 == 1 {
			chat = "chat-B"
		}
		user := string(rune('a' + (i % 10)))
		go func(c, u string) {
			defer wg.Done()
			err := sched.Submit(context.Background(), c, u, true, nil, func(ctx context.Context) {
				cur := active.Add(1)
				for {
					prev := maxObserved.Load()
					if cur <= prev || maxObserved.CompareAndSwap(prev, cur) {
						break
					}
				}
				time.Sleep(10 * time.Millisecond)
				active.Add(-1)
				completed.Add(1)
			})
			if err != nil {
				t.Errorf("unexpected submit error: %v", err)
			}
		}(chat, user)
	}
	wg.Wait()
	if completed.Load() != 40 {
		t.Fatalf("expected 40 completed, got %d", completed.Load())
	}
	if maxObserved.Load() > 4 {
		t.Fatalf("exceeded MaxGlobal=4: observed %d", maxObserved.Load())
	}
}

func TestSchedulerPanicRecoveryReleasesSlot(t *testing.T) {
	sched := New(Options{MaxGlobal: 1, MaxPerGroup: 1, MaxQueuePerUser: 2, RateLimitPerMin: 20})
	defer sched.Close()

	err := sched.Submit(context.Background(), "chat-p", "u1", true, nil, func(ctx context.Context) {
		panic("simulated unexpected handler panic")
	})
	if err == nil {
		t.Fatal("expected error after panicked task")
	}

	// Slot must be cleanly released so a subsequent task succeeds immediately.
	ran := false
	err = sched.Submit(context.Background(), "chat-p", "u1", true, nil, func(ctx context.Context) {
		ran = true
	})
	if err != nil || !ran {
		t.Fatalf("expected follow-up task after panic to succeed, err=%v ran=%v", err, ran)
	}
}

func TestQueueTimeoutSameUserNonHeadAndPromotion(t *testing.T) {
	sched := New(Options{MaxGlobal: 1, MaxPerGroup: 1, MaxQueuePerUser: 4, RateLimitPerMin: 100})
	defer sched.Close()

	started1 := make(chan struct{})
	release1 := make(chan struct{})
	done1 := make(chan error, 1)
	go func() {
		done1 <- sched.SubmitWithQueueTimeout(context.Background(), "c1", "u1", false, 5*time.Second, nil, func(ctx context.Context) {
			close(started1)
			<-release1
		})
	}()
	<-started1

	// Queue u1 task #2 (short timeout, NOT yet in waitOrder) and u1 task #3 (long timeout).
	var ran2, ran3 atomic.Bool
	done2 := make(chan error, 1)
	go func() {
		done2 <- sched.SubmitWithQueueTimeout(context.Background(), "c1", "u1", false, 50*time.Millisecond, nil, func(ctx context.Context) {
			ran2.Store(true)
		})
	}()
	deadline := time.Now().Add(time.Second)
	for sched.Stats("c1").QueuedGlobal < 1 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	done3 := make(chan error, 1)
	go func() {
		done3 <- sched.SubmitWithQueueTimeout(context.Background(), "c1", "u1", false, 5*time.Second, nil, func(ctx context.Context) {
			ran3.Store(true)
		})
	}()

	// Task #2 must expire with ErrQueueTimeout while task #1 is still running!
	select {
	case err := <-done2:
		if !errors.Is(err, ErrQueueTimeout) {
			t.Fatalf("expected ErrQueueTimeout for task2, got %v", err)
		}
	case <-time.After(time.Second):
		close(release1)
		t.Fatal("same-user queued task2 did not expire while task1 was running")
	}
	if ran2.Load() {
		t.Fatal("expired task2 should never run")
	}

	// Release task #1 -> task #3 must be promoted cleanly and run to completion.
	close(release1)
	if err := <-done1; err != nil {
		t.Fatalf("task1 failed: %v", err)
	}
	select {
	case err := <-done3:
		if err != nil || !ran3.Load() {
			t.Fatalf("task3 should have completed after task2 expired, err=%v ran=%v", err, ran3.Load())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("task3 was lost after task2 timed out")
	}
	if snap := sched.Stats("c1"); snap.ActiveGlobal != 0 || snap.QueuedGlobal != 0 {
		t.Fatalf("scheduler counts leaked: %+v", snap)
	}
}

func TestQueueTimeoutConcurrentWithCancelAndClose(t *testing.T) {
	sched := New(Options{MaxGlobal: 2, MaxPerGroup: 1, MaxQueuePerUser: 8, RateLimitPerMin: 500})

	var wg sync.WaitGroup
	var executed atomic.Int32
	for i := 0; i < 36; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			chat := "cA"
			if i%2 == 1 {
				chat = "cB"
			}
			user := string(rune('a' + (i % 6)))
			qTimeout := time.Duration(5+(i%7)*8) * time.Millisecond
			err := sched.SubmitWithQueueTimeout(context.Background(), chat, user, true, qTimeout, nil, func(ctx context.Context) {
				executed.Add(1)
				select {
				case <-time.After(20 * time.Millisecond):
				case <-ctx.Done():
				}
			})
			if err != nil && !errors.Is(err, ErrQueueTimeout) && !errors.Is(err, context.Canceled) && !errors.Is(err, ErrStopped) {
				t.Errorf("unexpected error: %v", err)
			}
		}()
	}

	// Interleave CancelUser, CancelChat, CancelUserAllChats, and finally Close under load.
	time.Sleep(15 * time.Millisecond)
	sched.CancelUser("cA", "a")
	time.Sleep(10 * time.Millisecond)
	sched.CancelUserAllChats("b")
	time.Sleep(10 * time.Millisecond)
	sched.CancelChat("cB")
	time.Sleep(15 * time.Millisecond)
	sched.Close()

	doneAll := make(chan struct{})
	go func() { wg.Wait(); close(doneAll) }()
	select {
	case <-doneAll:
	case <-time.After(3 * time.Second):
		t.Fatal("some submitted tasks hung after concurrent timeout/cancel/close")
	}
	if snap := sched.Stats(""); snap.ActiveGlobal != 0 || snap.QueuedGlobal != 0 {
		t.Fatalf("scheduler counts non-zero after concurrent timeout/cancel/close: %+v", snap)
	}
}

func TestSubmitRejectedDoesNotConsumeRateQuota(t *testing.T) {
	// Case 1: ErrUserQueueFull must not consume per-minute rate limit tokens.
	sched := New(Options{MaxGlobal: 1, MaxPerGroup: 1, MaxQueuePerUser: 1, RateLimitPerMin: 2})
	defer sched.Close()

	started := make(chan struct{})
	release := make(chan struct{})
	done1 := make(chan error, 1)
	go func() {
		done1 <- sched.Submit(context.Background(), "c1", "u1", false, nil, func(ctx context.Context) {
			close(started)
			<-release
		})
	}()
	<-started

	// Queue is now full for u1 (inFlight == 1 == MaxQueuePerUser).
	// Repeated rejected submissions must all return ErrUserQueueFull and never burn rate quota.
	for i := 0; i < 5; i++ {
		err := sched.Submit(context.Background(), "c1", "u1", false, nil, func(ctx context.Context) {})
		if !errors.Is(err, ErrUserQueueFull) {
			close(release)
			t.Fatalf("attempt %d: expected ErrUserQueueFull, got %v", i+1, err)
		}
	}

	close(release)
	if err := <-done1; err != nil {
		t.Fatalf("task1 failed: %v", err)
	}

	// Second real submission must still succeed using the 2nd rate token.
	ran := false
	if err := sched.Submit(context.Background(), "c1", "u1", false, nil, func(ctx context.Context) {
		ran = true
	}); err != nil || !ran {
		t.Fatalf("expected 2nd submission to succeed with remaining rate quota, err=%v ran=%v", err, ran)
	}

	// Third submission within the same minute must now hit ErrRateLimited.
	if err := sched.Submit(context.Background(), "c1", "u1", false, nil, func(ctx context.Context) {}); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("expected ErrRateLimited on 3rd submission, got %v", err)
	}

	// Case 2: ErrStopped must not consume rate quota either.
	closedSched := New(Options{MaxGlobal: 1, MaxPerGroup: 1, MaxQueuePerUser: 2, RateLimitPerMin: 1})
	closedSched.Close()
	for i := 0; i < 3; i++ {
		if err := closedSched.Submit(context.Background(), "c2", "u2", false, nil, func(ctx context.Context) {}); !errors.Is(err, ErrStopped) {
			t.Fatalf("closed submit %d: expected ErrStopped, got %v", i+1, err)
		}
	}
	if !closedSched.AllowRate("c2", "u2", false) {
		t.Fatal("stopped scheduler consumed rate quota on rejected submissions")
	}
}

func TestUpdateOptionsRuntimeBoundsAndDispatch(t *testing.T) {
	sched := New(Options{MaxGlobal: 1, MaxPerGroup: 1, MaxQueuePerUser: 1, RateLimitPerMin: 1})
	defer sched.Close()

	started1 := make(chan struct{})
	release1 := make(chan struct{})
	done1 := make(chan error, 1)
	go func() {
		done1 <- sched.Submit(context.Background(), "c1", "u1", false, nil, func(ctx context.Context) {
			close(started1)
			<-release1
		})
	}()
	<-started1

	// u2 queues behind u1 because MaxGlobal=1.
	started2 := make(chan struct{})
	release2 := make(chan struct{})
	done2 := make(chan error, 1)
	go func() {
		done2 <- sched.Submit(context.Background(), "c1", "u2", false, nil, func(ctx context.Context) {
			close(started2)
			<-release2
		})
	}()
	deadline := time.Now().Add(time.Second)
	for sched.Stats("c1").QueuedGlobal < 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if sched.Stats("c1").QueuedGlobal != 1 {
		close(release1)
		close(release2)
		t.Fatalf("expected u2 queued, got %+v", sched.Stats("c1"))
	}

	// Hot-update options to raise concurrency, queue depth, and rate limit.
	sched.UpdateOptions(Options{MaxGlobal: 2, MaxPerGroup: 2, MaxQueuePerUser: 3, RateLimitPerMin: 5})

	// u2 must be dispatched immediately while u1 is still running!
	select {
	case <-started2:
	case <-time.After(time.Second):
		close(release1)
		close(release2)
		t.Fatal("UpdateOptions did not dispatch queued task after capacity increase")
	}

	// u1 can now enqueue a 2nd task because MaxQueuePerUser increased from 1 to 3 and RateLimitPerMin to 5.
	done3 := make(chan error, 1)
	go func() {
		done3 <- sched.Submit(context.Background(), "c1", "u1", false, nil, func(ctx context.Context) {})
	}()
	deadline = time.Now().Add(time.Second)
	for sched.Stats("c1").QueuedGlobal < 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if sched.Stats("c1").QueuedGlobal != 1 {
		close(release1)
		close(release2)
		t.Fatalf("expected u1 follow-up queued under updated limits, got %+v", sched.Stats("c1"))
	}

	close(release1)
	close(release2)
	for i, ch := range []chan error{done1, done2, done3} {
		select {
		case err := <-ch:
			if err != nil {
				t.Fatalf("task %d failed: %v", i+1, err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("task %d timed out", i+1)
		}
	}
	if snap := sched.Stats("c1"); snap.ActiveGlobal != 0 || snap.QueuedGlobal != 0 {
		t.Fatalf("scheduler counts leaked after UpdateOptions: %+v", snap)
	}
}

func TestSchedulerQueueReasonAndHasUserTask(t *testing.T) {
	s := New(Options{MaxGlobal: 1, MaxPerGroup: 1, MaxQueuePerUser: 3, RateLimitPerMin: 10})
	defer s.Close()

	if s.HasUserTask("c1", "alice") {
		t.Fatal("idle user reported HasUserTask=true")
	}

	started1 := make(chan struct{})
	release1 := make(chan struct{})
	var r1, rSame, rOther QueueReason
	done1 := make(chan error, 1)
	go func() {
		done1 <- s.SubmitWithOptions(t.Context(), "c1", "alice", false, SubmitOptions{
			OnQueueReason: func(r QueueReason) { r1 = r },
		}, nil, func(context.Context) {
			close(started1)
			<-release1
		})
	}()
	<-started1
	if r1 != QueueNone || !s.HasUserTask("c1", "alice") || s.HasUserTask("c1", "bob") {
		t.Fatalf("unexpected active state: r1=%v alice=%v bob=%v", r1, s.HasUserTask("c1", "alice"), s.HasUserTask("c1", "bob"))
	}

	admittedSame := make(chan struct{})
	doneSame := make(chan error, 1)
	go func() {
		doneSame <- s.SubmitWithOptions(t.Context(), "c1", "alice", false, SubmitOptions{
			OnQueueReason: func(r QueueReason) { rSame = r },
		}, func(int) { close(admittedSame) }, func(context.Context) {})
	}()
	<-admittedSame

	admittedOther := make(chan struct{})
	doneOther := make(chan error, 1)
	go func() {
		doneOther <- s.SubmitWithOptions(t.Context(), "c1", "bob", false, SubmitOptions{
			OnQueueReason: func(r QueueReason) { rOther = r },
		}, func(int) { close(admittedOther) }, func(context.Context) {})
	}()
	<-admittedOther

	if rSame != QueueSameUser || rOther != QueueCapacity || !s.HasUserTask("c1", "bob") {
		t.Fatalf("unexpected queue reasons: rSame=%v rOther=%v bobTask=%v", rSame, rOther, s.HasUserTask("c1", "bob"))
	}
	close(release1)
	for _, ch := range []chan error{done1, doneSame, doneOther} {
		if err := <-ch; err != nil {
			t.Fatal(err)
		}
	}
	if s.HasUserTask("c1", "alice") || s.HasUserTask("c1", "bob") {
		t.Fatal("HasUserTask remained true after completion")
	}
}
