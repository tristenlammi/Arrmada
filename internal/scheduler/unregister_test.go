package scheduler

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

// An unregistered task leaves the list, stops ticking, and can't be run now; registering
// it again gives one task, not two.
func TestUnregister(t *testing.T) {
	s := New(quietLogger())
	var runs int32
	fn := func(context.Context) error { atomic.AddInt32(&runs, 1); return nil }
	ctx, cancel := context.WithCancel(context.Background())
	defer func() { cancel(); s.Wait() }()
	s.Start(ctx)
	s.Register("opt", 5*time.Millisecond, false, fn)
	time.Sleep(30 * time.Millisecond)
	if !s.Unregister("opt") {
		t.Fatal("Unregister didn't find the task")
	}
	if s.Unregister("opt") {
		t.Error("a second Unregister found it again")
	}
	if _, ok := s.Status("opt"); ok {
		t.Error("the task is still listed")
	}
	if _, _, err := s.RunNow("opt", ""); !errors.Is(err, ErrUnknownTask) {
		t.Errorf("RunNow after Unregister: %v", err)
	}
	time.Sleep(10 * time.Millisecond)
	after := atomic.LoadInt32(&runs)
	time.Sleep(30 * time.Millisecond)
	if atomic.LoadInt32(&runs) != after {
		t.Error("the task kept ticking after Unregister")
	}
	s.Register("opt", time.Hour, false, fn)
	n := 0
	for _, st := range s.Snapshot() {
		if st.Name == "opt" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%d copies after registering again, want 1", n)
	}
}

// A run sees what started it.
func TestTriggerOf(t *testing.T) {
	s := New(quietLogger())
	got := make(chan string, 2)
	s.Register("t", time.Hour, true, func(ctx context.Context) error { got <- TriggerOf(ctx); return nil })
	ctx, cancel := context.WithCancel(context.Background())
	defer func() { cancel(); s.Wait() }()
	s.Start(ctx)
	if tr := <-got; tr != TriggerSchedule {
		t.Errorf("scheduled run's trigger = %q", tr)
	}
	for {
		if _, _, err := s.RunNow("t", ""); !errors.Is(err, ErrBusy) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if tr := <-got; tr != TriggerManual {
		t.Errorf("Run now's trigger = %q", tr)
	}
	if TriggerOf(context.Background()) != "" {
		t.Error("a plain context has a trigger")
	}
}
