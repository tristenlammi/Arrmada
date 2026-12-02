package library

import (
	"testing"

	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
)

// Arrmada's TorBox temp names are skipped as videos only while TorBox is in use; Off, a
// stray one reads as an ordinary file, exactly as on main.
func TestTempNamesOnlySkippedWhileTorBoxIsOn(t *testing.T) {
	name := "/media/movies/Film (2001)/.arrmada-xchg-1-Film (2001).mkv"
	debridpath.Clear()
	if !isVideo(name) {
		t.Fatal("Off: a stray temp name should read as a video, as on main")
	}
	debridpath.Set(debridpath.Roots{Arrmada: "/mnt/debrid/arrmada", TorBox: "/mnt/debrid/torbox"})
	defer debridpath.Clear()
	if isVideo(name) {
		t.Fatal("On: a temp name was taken for a video")
	}
}
