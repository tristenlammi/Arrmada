package debrid

import (
	"context"
	"testing"
	"time"
)

// hangingProvider never answers a delete or a list until its context ends.
type hangingProvider struct{ *serveProvider }

func (hangingProvider) Delete(ctx context.Context, _ string) error {
	<-ctx.Done()
	return ctx.Err()
}

func (hangingProvider) List(ctx context.Context) ([]Item, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// ctxSettings refuses a write on a context that has ended, as the real settings store's
// database write does.
type ctxSettings struct{ SettingStore }

func (c ctxSettings) Set(ctx context.Context, k, v string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return c.SettingStore.Set(ctx, k, v)
}

// A TorBox that hangs: each call runs out its own deadline, the attempt is still recorded
// (on a fresh context), and after MaxDeleteAttempts Arrmada gives up, so Off isn't blocked
// forever.
func TestHangingTorBoxStillReachesGiveUp(t *testing.T) {
	f := newServeFixture(t)
	ctx := context.Background()
	f.s.Settings = ctxSettings{f.s.Settings}
	f.s.CallTimeout = 20 * time.Millisecond
	f.s.Provider = hangingProvider{f.p}
	exec(t, f.s.DB, `INSERT INTO debrid_items (id, remote_id, name) VALUES (5, '888', 'Hung')`)
	for i := 1; i <= MaxDeleteAttempts; i++ {
		if _, err := f.s.Repoint(ctx); err != nil {
			t.Fatal(err)
		}
		f.s.WaitCleanup()
		fails := f.s.CleanupFailures(ctx)
		if len(fails) != 1 || fails[0].Attempts != i {
			t.Fatalf("after try %d: %+v", i, fails)
		}
	}
	if !f.s.CleanupFailures(ctx)[0].Dropped {
		t.Fatal("never gave up")
	}
	if _, err := f.s.SetState(ctx, StateOff); err != nil {
		t.Fatalf("off after giving up: %v", err)
	}
}

// A sweep while a removal is running doesn't start a second one (no attempt counted twice).
func TestNoSecondRemovalWhileOneRuns(t *testing.T) {
	f := newServeFixture(t)
	ctx := context.Background()
	f.s.CallTimeout = 300 * time.Millisecond
	f.s.Provider = hangingProvider{f.p}
	exec(t, f.s.DB, `INSERT INTO debrid_items (id, remote_id, name) VALUES (5, '888', 'Hung')`)
	for i := 0; i < 3; i++ {
		if _, err := f.s.Repoint(ctx); err != nil {
			t.Fatal(err)
		}
	}
	f.s.WaitCleanup()
	if fails := f.s.CleanupFailures(ctx); len(fails) != 1 || fails[0].Attempts != 1 {
		t.Fatalf("three sweeps during one removal: %+v", fails)
	}
}

// The card's Dismiss forgets a failure.
func TestDismissCleanupFailure(t *testing.T) {
	f := newServeFixture(t)
	ctx := context.Background()
	f.s.setFailure(ctx, 5, &CleanupFailure{TorrentID: "888", Name: "x", Attempts: 1})
	if err := f.s.DismissCleanupFailure(ctx, "nope"); err != ErrNotFound {
		t.Fatalf("unknown: %v", err)
	}
	if err := f.s.DismissCleanupFailure(ctx, "888"); err != nil || len(f.s.CleanupFailures(ctx)) != 0 {
		t.Fatalf("dismiss: %v %+v", err, f.s.CleanupFailures(ctx))
	}
}
