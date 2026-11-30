package debrid

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
	"github.com/tristenlammi/arrmada/internal/library"
)

// Phase 4 verification fix: on the fallback exchange (no renameat2 flags: NFS, Unraid's
// shfs), a file lands at the path between "path -> .arrmada-xchg-*" and "link -> path".
// The original sits at the exchange's temp name. Recovery must find it there, never take
// the file at the path for it, and never say it was put back: the original goes the way
// Delete file sends it (the bin), the other file stays untouched.
func TestOffloadRecoveryFindsTheOriginalBesideAnIntruder(t *testing.T) {
	defer debridpath.ForceFallbackForTest()()
	o := newOffFixture(t, synthetic(4096, 90))
	o.s.RemoveLocal = func(aside, orig string) error {
		_, err := library.RemoveToBinAs(library.SingleBin(o.bin), aside, orig)
		return err
	}
	intruder := synthetic(5000, 90)
	once := true
	defer debridpath.SetMidExchangeForTest(func(p string) {
		if once && p == o.lib {
			once = false
			_ = os.WriteFile(p, intruder, 0o644)
		}
	})()
	_, err := o.s.Offload(context.Background(), o.req())
	o.s.WaitCleanup()
	if err == nil || strings.Contains(err.Error(), "was put back") {
		t.Fatalf("offload: %v; it must not say the file was put back", err)
	}
	if got, _ := os.ReadFile(o.lib); !bytes.Equal(got, intruder) {
		t.Fatal("the file that took the path was changed")
	}
	es, _ := os.ReadDir(filepath.Dir(o.lib))
	for _, e := range es {
		if strings.HasPrefix(e.Name(), ".arrmada-") {
			t.Errorf("left beside the path: %s", e.Name())
		}
	}
	if n := binHolds(t, o.bin, o.bytes); n != 1 {
		t.Fatalf("the original is in the bin %d times, want 1", n)
	}
	if j := o.s.Settings.Get(context.Background(), KeyOffloadJournal, ""); j != "" {
		t.Fatalf("journal left: %s", j)
	}
}

// The same window, found by start-up recovery after a crash: the original at the
// exchange's temp name, another file at the path, the link never swapped in.
func TestOffloadStartupRecoveryFindsTheOriginalBesideAnIntruder(t *testing.T) {
	ctx := context.Background()
	o := newOffFixture(t, synthetic(4096, 90))
	o.s.RemoveLocal = func(aside, orig string) error {
		_, err := library.RemoveToBinAs(library.SingleBin(o.bin), aside, orig)
		return err
	}
	dir, base := filepath.Dir(o.lib), filepath.Base(o.lib)
	ns := strconv.FormatInt(time.Now().UnixNano(), 10)
	held := filepath.Join(dir, ".arrmada-xchg-"+ns+"-"+base)
	tmp := filepath.Join(dir, ".arrmada-offload-"+ns+"-"+base)
	if err := os.Rename(o.lib, held); err != nil {
		t.Fatal(err)
	}
	intruder := synthetic(5000, 90)
	writeBytes(t, o.lib, intruder)
	target := filepath.Join(o.roots.Arrmada, "501", "Sintel", "Sintel.mkv")
	if err := os.Symlink(target, tmp); err != nil {
		t.Fatal(err)
	}
	e := journalEntry{Path: o.lib, Aside: tmp, Target: target, Size: int64(len(o.bytes)), Rows: []RowRef{{Kind: RowMovie, ID: 1}}, At: time.Now().Unix()}
	if err := o.s.journal(ctx, &e); err != nil {
		t.Fatal(err)
	}
	o.s.RecoverOffloads(ctx)
	if got, _ := os.ReadFile(o.lib); !bytes.Equal(got, intruder) {
		t.Fatal("the file at the path was changed")
	}
	if _, err := os.Lstat(held); !os.IsNotExist(err) {
		t.Fatal("the original was left at the exchange's temp name")
	}
	if n := binHolds(t, o.bin, o.bytes); n != 1 {
		t.Fatalf("the original is in the bin %d times, want 1", n)
	}
	if o.s.offloadsPending(ctx) {
		t.Fatal("the journal entry stayed")
	}
}

// Turning off waits for an interrupted Delete (Locally) to be put right: Off never leaves
// a local file stranded at a temp name the scans skip.
func TestTurnOffWaitsForOffloadRecovery(t *testing.T) {
	ctx := context.Background()
	o := newOffFixture(t, synthetic(4096, 90))
	dir, base := filepath.Dir(o.lib), filepath.Base(o.lib)
	held := filepath.Join(dir, ".arrmada-xchg-"+strconv.FormatInt(time.Now().UnixNano(), 10)+"-"+base)
	if err := os.Rename(o.lib, held); err != nil {
		t.Fatal(err)
	}
	writeBytes(t, o.lib, synthetic(5000, 90)) // another file at the path; RemoveLocal unset, so it can't settle
	e := journalEntry{Path: o.lib, Aside: filepath.Join(dir, ".arrmada-offload-1-"+base), Size: int64(len(o.bytes)), Rows: []RowRef{{Kind: RowMovie, ID: 1}}}
	if err := o.s.journal(ctx, &e); err != nil {
		t.Fatal(err)
	}
	if _, err := o.s.SetState(ctx, StateOff); !errors.Is(err, ErrOffloadPending) {
		t.Fatalf("Off with an interrupted Delete (Locally) still recorded: %v", err)
	}
	if err := o.s.BeginTurnOff(ctx, TurnOffBringBack); err != nil {
		t.Fatal(err)
	}
	o.s.WaitTurnOff()
	if !o.s.Active(ctx) || !o.s.TurningOff(ctx) {
		t.Fatal("turned off while the local file sat at a temp name")
	}
	if got, _ := os.ReadFile(held); !bytes.Equal(got, o.bytes) {
		t.Fatal("the original changed")
	}
}

// binHolds counts the files in the bin with exactly want's bytes.
func binHolds(t *testing.T, bin string, want []byte) int {
	t.Helper()
	n := 0
	_ = filepath.Walk(bin, func(p string, fi os.FileInfo, err error) error {
		if err == nil && fi.Mode().IsRegular() && !strings.HasSuffix(p, library.RecycleMetaExt) {
			if b, _ := os.ReadFile(p); bytes.Equal(b, want) {
				n++
			}
		}
		return nil
	})
	return n
}
