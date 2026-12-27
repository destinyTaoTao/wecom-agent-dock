package scheduler

import (
	"context"
	"testing"
	"time"
)

func TestDefaultFiveWorkersAndQueuedFollowup(t *testing.T) {
	s := New(Options{})
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	started := make(chan string, 7)
	finished := make(chan error, 7)
	hold := map[string]chan struct{}{}
	for _, id := range []string{"a", "b", "c", "d", "e", "f", "a2"} {
		hold[id] = make(chan struct{})
	}
	submit := func(user, id string, queued bool) {
		t.Helper()
		admitted := make(chan int, 1)
		go func() {
			finished <- s.Submit(ctx, "room", user, false, func(n int) { admitted <- n }, func(run context.Context) {
				started <- id
				select {
				case <-hold[id]:
				case <-run.Done():
				}
			})
		}()
		select {
		case pos := <-admitted:
			if (pos > 0) != queued {
				t.Fatalf("%s pos=%d", id, pos)
			}
		case <-ctx.Done():
			t.Fatal("admission timed out")
		}
	}
	expect := func(id string) {
		t.Helper()
		select {
		case got := <-started:
			if got != id {
				t.Fatalf("started %s before %s", got, id)
			}
		case <-ctx.Done():
			t.Fatal("dispatch timed out")
		}
	}
	for _, id := range []string{"a", "b", "c", "d", "e"} {
		submit(id, id, false)
		expect(id)
	}
	submit("a", "a2", true)
	submit("f", "f", true)
	if st := s.Stats("room"); st.ActiveInChat != 5 || st.QueuedInChat != 2 {
		t.Fatalf("capacity: %+v", st)
	}
	close(hold["b"])
	expect("f")
	close(hold["a"])
	expect("a2")
	for _, id := range []string{"c", "d", "e", "f", "a2"} {
		close(hold[id])
	}
	for range 7 {
		if err := <-finished; err != nil {
			t.Fatal(err)
		}
	}
	if st := s.Stats("room"); st.ActiveGlobal != 0 || st.QueuedGlobal != 0 {
		t.Fatalf("slots leaked: %+v", st)
	}
}
