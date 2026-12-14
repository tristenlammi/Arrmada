package debridpath

import (
	"os"
	"path/filepath"
	"testing"
)

func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
}

// SkipRead: a path in a mount, a link into one (absolute, relative, through another link),
// are all TorBox's; a local file and a link to a local file are not.
func TestSkipReadFollowsLinksWithoutEnteringTheMount(t *testing.T) {
	r, lib := setRoots(t)
	inMount := filepath.Join(r.Arrmada, "1", "Hope.mkv")
	// The target is never created: SkipRead must answer from the link alone, never by
	// looking inside the mount (a stalled mount would hang a stat).
	direct := filepath.Join(lib, "Hope (2026)", "Hope (2026).mkv")
	symlink(t, inMount, direct)
	relTarget, err := filepath.Rel(filepath.Join(lib, "Rel"), filepath.Join(r.TorBox, "x", "Rel.mkv"))
	if err != nil {
		t.Fatal(err)
	}
	relative := filepath.Join(lib, "Rel", "Rel.mkv")
	symlink(t, relTarget, relative)
	chained := filepath.Join(lib, "Chain", "Chain.mkv")
	symlink(t, direct, chained)
	local := filepath.Join(lib, "Local (2020)", "Local (2020).mkv")
	write(t, local, 10)
	toLocal := filepath.Join(lib, "Alias", "Alias.mkv")
	symlink(t, local, toLocal)

	for p, want := range map[string]bool{
		inMount: true, r.TorBox: true, direct: true, relative: true, chained: true,
		local: false, toLocal: false, filepath.Join(lib, "nope.mkv"): false, "": false,
	} {
		if got := SkipRead(p); got != want {
			t.Errorf("SkipRead(%s) = %v, want %v", p, got, want)
		}
	}
}

// Before the debrid service has set its roots (boot) or with the switch Off, a link into
// the default mount base is still never read; mounts set earlier in the run stay avoided.
func TestSkipReadWithoutRoots(t *testing.T) {
	Clear()
	base := t.TempDir()
	def := filepath.Join(base, "mnt", "debrid")
	t.Cleanup(SetFallbackForTest(def))

	lib := filepath.Join(base, "lib")
	link := filepath.Join(lib, "Hope (2026)", "Hope (2026).mkv")
	symlink(t, filepath.Join(def, "arrmada", "1", "Hope.mkv"), link)
	if !SkipRead(link) {
		t.Fatal("a link into the default mount base was read with no roots set")
	}

	custom := filepath.Join(base, "elsewhere", "arrmada")
	other := filepath.Join(lib, "Other", "Other.mkv")
	symlink(t, filepath.Join(custom, "2", "Other.mkv"), other)
	if SkipRead(other) {
		t.Fatal("a link into an unknown folder counted as TorBox's")
	}
	Set(Roots{Arrmada: custom})
	Clear() // the switch went Off; the mount is still mounted until the owner unmounts it
	if !SkipRead(other) {
		t.Fatal("a link into a mount set earlier in the run was read after Off")
	}
	if IsDebrid(other) {
		t.Fatal("IsDebrid changed: Off must still answer as if debrid didn't exist")
	}
}
