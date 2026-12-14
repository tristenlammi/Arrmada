package subtitles

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
)

// A file served from TorBox (a library link into a debrid mount) is never read whole: no
// extraction from the file, no whisper, no audio for a sync check. Providers are still
// asked.
func TestDebridFileOnlyAsksProviders(t *testing.T) {
	prov := &fakeProvider{canDownload: true}
	ai := &fakeAI{avail: true, transcribe: true, translate: true}
	mi := &mediaInfo{AudioLangs: []string{"eng"}, Audio: []AudioTrack{{Index: 0, Lang: "eng"}},
		Subs: []SubTrack{{Index: 0, Codec: "subrip", Lang: "eng", Text: true}}}
	s, video := ladderFixture(t, "en", mi, prov, ai)
	extracted := 0
	s.extract = func(context.Context, string, []extractPick) error { extracted++; return nil }

	// The video becomes a link into a TorBox mount.
	mnt := filepath.Join(t.TempDir(), "mnt", "torbox")
	target := filepath.Join(mnt, "Movie", "Movie.mkv")
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("remote"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(video); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, video); err != nil {
		t.Fatal(err)
	}
	debridpath.Set(debridpath.Roots{TorBox: mnt})
	t.Cleanup(debridpath.Clear)

	job := runJob(s)
	if extracted != 0 || len(ai.calls) != 0 {
		t.Fatalf("read the file: extract=%d ai=%v", extracted, ai.calls)
	}
	if prov.searches != 1 {
		t.Errorf("providers asked %d times, want 1", prov.searches)
	}
	if job.State == StateFailed {
		t.Errorf("state = %s (%s)", job.State, job.Note)
	}
	if _, err := s.newJobAudio(video, mi).wav(context.Background(), 0); !errors.Is(err, errDebridAudio) {
		t.Errorf("audio of a debrid file: %v", err)
	}
	// A redo would read the file: refused for a debrid file.
	redo := s.enqueue(&Job{Kind: "movie", MovieID: 1, Title: "Movie", Priority: PrioManual, Redo: true})
	s.pop()
	s.process(context.Background(), redo)
	if redo.State != StateSkipped || len(ai.calls) != 0 {
		t.Errorf("redo: %s %q ai=%v", redo.State, redo.Note, ai.calls)
	}

	// Off: the mount is still mounted until the owner unmounts it, so a link into it is
	// still never read (debridpath.SkipRead remembers the roots; a stalled mount once hung
	// an update). The same path as a local file is read as before.
	debridpath.Clear()
	runJob(s)
	if extracted != 0 {
		t.Errorf("off: a link into the old mount was extracted from (%d)", extracted)
	}
	if err := os.Remove(video); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(video, []byte("local"), 0o644); err != nil {
		t.Fatal(err)
	}
	runJob(s)
	if extracted != 1 {
		t.Errorf("a local file: extract ran %d times, want 1", extracted)
	}
}
