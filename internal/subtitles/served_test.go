package subtitles

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
)

// servedLink makes a library link into a debrid mount whose target doesn't exist (a read
// through it would fail; on a real stalled mount it would hang) and sets the roots.
func servedLink(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	mnt := filepath.Join(base, "mnt", "arrmada")
	link := filepath.Join(base, "lib", "Hope (2026)", "Hope (2026).mkv")
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(mnt, "1", "Hope.mkv"), link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	debridpath.Set(debridpath.Roots{Arrmada: mnt})
	t.Cleanup(debridpath.Clear)
	return link
}

// A film served from TorBox is never probed, listened to (the background language
// identification) or extracted from; a local film still is.
func TestServedFileIsNeverReadBySubtitles(t *testing.T) {
	ai := &listeningAI{fakeAI: &fakeAI{avail: true, transcribe: true}, heard: map[int]DetectedLang{1: {"de", 0.9}}}
	s, local, probes := identifyFixture(t, func() *mediaInfo {
		return &mediaInfo{DurationSec: 5400, Audio: []AudioTrack{{Index: 0, Lang: "eng"}, {Index: 1, Lang: "und"}}}
	}, ai)
	served := servedLink(t)
	ctx := t.Context()
	det := s.identifier(ctx)
	if det == nil {
		t.Fatal("no identifier")
	}

	s.identifyFile(ctx, det, identifyItem{served, "Hope"})
	if *probes != 0 || len(ai.takeCalls()) != 0 {
		t.Fatalf("a served film was probed (%d) or listened to", *probes)
	}
	if _, err := s.probeCachedAt(ctx, 0, served); !errors.Is(err, errServed) {
		t.Fatalf("probe of a served film: %v, want errServed", err)
	}
	if s.cachedProbe(ctx, served) != nil || *probes != 0 {
		t.Fatal("the cache read of a served film probed it")
	}
	extracted := 0
	s.extractAudio = func(context.Context, string, int, string) error { extracted++; return nil }
	a := s.newJobAudio(served, nil)
	if _, err := a.wav(ctx, 0); !errors.Is(err, errDebridAudio) || extracted != 0 {
		t.Fatalf("a served film's audio was extracted (%d, %v)", extracted, err)
	}
	a.close()

	s.identifyFile(ctx, det, identifyItem{local, "Local"})
	if *probes != 1 || len(ai.takeCalls()) != 1 {
		t.Fatalf("the local film: %d probes, want it probed and listened to", *probes)
	}
}
