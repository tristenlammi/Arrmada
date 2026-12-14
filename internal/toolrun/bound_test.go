package toolrun

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
)

// A tool asked to read a file served from TorBox (a library link into a debrid mount) is
// refused before it starts — the backstop for a background job that forgot to skip one —
// unless the debrid code's own check asked (AllowServed). A local path starts as usual.
func TestServedPathIsRefusedUnlessAllowed(t *testing.T) {
	base := t.TempDir()
	mnt := filepath.Join(base, "mnt", "arrmada")
	link := filepath.Join(base, "lib", "Hope.mkv")
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(mnt, "1", "Hope.mkv"), link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	debridpath.Set(debridpath.Roots{Arrmada: mnt})
	t.Cleanup(debridpath.Clear)

	const missing = "arrmada-no-such-tool"
	err := Command(context.Background(), Normal, missing, "-v", "quiet", "-i", link).Run()
	if !errors.Is(err, ErrServed) {
		t.Fatalf("served path: %v, want ErrServed", err)
	}
	err = Command(AllowServed(context.Background()), Normal, missing, "-i", link).Run()
	if errors.Is(err, ErrServed) || !errors.Is(err, exec.ErrNotFound) {
		t.Fatalf("allowed: %v, want the tool's own not-found", err)
	}
	local := filepath.Join(base, "lib", "Heat.mkv")
	if err := os.WriteFile(local, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Command(context.Background(), Normal, missing, "-i", local).Run(); errors.Is(err, ErrServed) {
		t.Fatal("a local file was refused")
	}
}

func TestProbeIsBoundedByDefault(t *testing.T) {
	for name, want := range map[string]bool{"ffprobe": true, "/usr/bin/ffprobe": true, `C:\ff\ffprobe.exe`: runtime.GOOS == "windows", "ffmpeg": false, "whisper-cli": false} {
		if got := isProbe(name); got != want {
			t.Errorf("isProbe(%q) = %v, want %v", name, got, want)
		}
	}
	c := Command(context.Background(), Normal, "ffprobe", "-version")
	dl, ok := c.ctx.Deadline()
	if !ok || time.Until(dl) > ProbeTimeout || time.Until(dl) < ProbeTimeout-time.Minute {
		t.Fatalf("ffprobe deadline %v (set %v), want about %v", time.Until(dl), ok, ProbeTimeout)
	}
	c.release()
	if _, ok := Command(context.Background(), Normal, "ffmpeg").ctx.Deadline(); ok {
		t.Fatal("ffmpeg got a default deadline; it should come from the call site")
	}
	if _, ok := CommandTimeout(context.Background(), 0, Normal, "ffprobe").ctx.Deadline(); ok {
		t.Fatal("CommandTimeout(0) added a deadline")
	}
}

// A tool that never finishes (a read stuck on a stalled disk) is killed, its whole group,
// at its deadline: the call returns instead of hanging.
func TestDeadlineKillsAStuckTool(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("process groups are Linux only")
	}
	start := time.Now()
	// The shell starts a child that would outlive a plain kill of the shell.
	err := CommandTimeout(context.Background(), 300*time.Millisecond, Background, "sh", "-c", "sleep 60 & wait").Run()
	if err == nil {
		t.Fatal("a stuck tool finished without error")
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Fatalf("took %v to give up on a tool with a 300ms deadline", took)
	}
}
