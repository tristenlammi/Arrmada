package debrid

import "sync"

// tracker counts background runs and lets a caller wait for them. Unlike a
// sync.WaitGroup, starting a run while someone is waiting is fine (the waiter waits for
// it too): a failed read can start the keeper at any moment.
type tracker struct {
	mu   sync.Mutex
	cond *sync.Cond
	n    int
}

func (t *tracker) init() {
	if t.cond == nil {
		t.cond = sync.NewCond(&t.mu)
	}
}

// Add starts one run.
func (t *tracker) Add() {
	t.mu.Lock()
	t.init()
	t.n++
	t.mu.Unlock()
}

// Done ends one run.
func (t *tracker) Done() {
	t.mu.Lock()
	t.init()
	t.n--
	if t.n <= 0 {
		t.n = 0
		t.cond.Broadcast()
	}
	t.mu.Unlock()
}

// Wait returns once no run is going.
func (t *tracker) Wait() {
	t.mu.Lock()
	t.init()
	for t.n > 0 {
		t.cond.Wait()
	}
	t.mu.Unlock()
}
