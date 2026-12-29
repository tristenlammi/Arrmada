package subtitles

import (
	"context"
	"errors"
	"testing"
	"time"
)

// #155: switching the local AI off stops the job it's on, empties its backlog, and leaves
// the languages only it could make waiting until it's switched on again.
func TestAISwitchOffStopsAndParks(t *testing.T) {
	ai := newGateAI()
	s, _ := laneFixture(t, "en", ai)
	ctx := context.Background()
	startWorkers(t, s)
	first := s.enqueue(&Job{Kind: "movie", MovieID: 1, Title: "Heat", Priority: PrioManual})
	select {
	case <-ai.started:
	case <-time.After(10 * time.Second):
		t.Fatal("whisper never started")
	}
	waiting := s.enqueue(&Job{Kind: "movie", MovieID: 3, Title: "Alien", Priority: PrioManual})
	deadline := time.Now().Add(10 * time.Second)
	for {
		s.mu.Lock()
		parked := waiting.lane() == LaneGPU && waiting.State == StateQueued
		s.mu.Unlock()
		if parked {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the second job never reached the AI lane")
		}
		time.Sleep(5 * time.Millisecond)
	}

	if err := s.SetAIEnabled(ctx, false); err != nil {
		t.Fatal(err)
	}
	waitState(t, s, first.ID, StateCancelled, 10*time.Second)
	waitState(t, s, waiting.ID, StateCancelled, 10*time.Second)
	if s.AIEnabled() || s.aiGen().available() {
		t.Error("the AI is still available after switching off")
	}

	// A new run doesn't use it, and says why.
	again := s.enqueue(&Job{Kind: "movie", MovieID: 1, Title: "Heat", Priority: PrioManual})
	waitState(t, s, again.ID, StateSkipped, 10*time.Second)
	select {
	case v := <-ai.started:
		t.Fatalf("whisper ran on %s while switched off", v)
	default:
	}
	rows, err := s.ledger.BackoffsFor(ctx, again.key())
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, b := range rows {
		found = found || (b.Reasons[RungAI] == ResultAIOff && b.ClearOn != nil)
	}
	if !found {
		t.Errorf("no row waiting on the AI switch: %+v", rows)
	}
	if _, err := s.QueueRedo(ctx, MediaRef{Kind: "movie", MovieID: 1}, RedoRequest{Lang: "en", Mode: ModeRedoAI}); !errors.Is(err, ErrAIOff) {
		t.Errorf("an AI redo while off = %v, want ErrAIOff", err)
	}

	// Back on: the wait is over.
	if err := s.SetAIEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	if rows, _ := s.ledger.BackoffsFor(ctx, again.key()); len(rows) != 0 {
		t.Errorf("still waiting after switching on: %+v", rows)
	}
	if !s.aiGen().available() {
		t.Error("the AI isn't available after switching back on")
	}
}

// Off with something else tried: that outcome is the reason, not the switch.
func TestAIOffIsNeverThePrimaryReason(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	b, ok := planBackoff(nil, "m:1", "en", "/v.mkv", []Outcome{
		{Lang: "en", Rung: RungOpenSubtitles, Result: ResultNoMatch}, {Lang: "en", Rung: RungAI, Result: ResultAIOff},
	}, now, time.Time{})
	if !ok || b.PrimaryReason != ResultNoMatch || b.NextRetryAt == 0 {
		t.Errorf("backoff = %+v, want no_match on a timer", b)
	}
}
