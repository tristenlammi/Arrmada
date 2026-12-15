package automation

import (
	"path/filepath"
	"testing"

	"github.com/tristenlammi/arrmada/internal/debrid"
	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
)

// Switching what's already served from TorBox to another release (the admin picks a second
// one in Choose release). Only links move: no local file is ever part of it.

// lowPack caches lightsLower (480p, worse than lightsPack under any profile) as item id.
func (r *offloadRig) lowPack(t *testing.T, id string, eps ...int) map[int]big {
	t.Helper()
	out := map[int]big{}
	var files []packFile
	for _, e := range eps {
		cp := bigMedia(200+e, 50)
		out[e] = cp
		files = append(files, packFile{sn: 1, e: e, copy: &cp, name: "Lights.S01E0" + string(rune('0'+e)) + ".480p.DVDRip.x264-LOW.mkv"})
	}
	r.cachePack(t, lightsLower, id, files...)
	return out
}

func TestPickSwitchesServedEpisodes(t *testing.T) {
	r := newEquivRig(t)
	s := r.addShow(t) // S01E01-E04
	local := bigMedia(1, 50)
	localPath := r.localEp(t, s.ID, 1, 4, local)
	var files []packFile
	first := map[int]big{}
	for e := 1; e <= 4; e++ {
		cp := bigMedia(100+e, 50)
		first[e] = cp
		files = append(files, packFile{sn: 1, e: e, copy: &cp})
	}
	r.cachePack(t, lightsPack, "701", files...)
	second := r.lowPack(t, "702", 1, 2, 3, 4)
	r.tb.ids = []string{"701", "702"}
	before := libraryHashes(t, r.tv, r.movies)
	row := func(e int) debrid.RowRef { return epRow(t, r, s.ID, 1, e) }
	if sum, err := r.c.PickFromTorBox(r.ctx, seriesRel(s.ID, 1, lightsPack), []debrid.RowRef{row(1), row(2), row(3)}); err != nil || sum.Linked != 3 {
		t.Fatalf("first pick %+v %v", sum, err)
	}

	// The release they play from has nothing to do for them; the other offers the switch.
	plan, err := r.c.PickPlanFor(r.ctx, seriesRel(s.ID, 1, lightsPack), nil)
	if err != nil || len(plan.Switch) != 0 || len(plan.Stay) != 3 || plan.Stay[0].Reason != pickSameRelease {
		t.Fatalf("same release %+v %v", plan, err)
	}
	low := seriesRel(s.ID, 1, lightsLower)
	plan, err = r.c.PickPlanFor(r.ctx, low, nil)
	if err != nil || !plan.Usable || len(plan.Switch) != 3 || len(plan.Swap) != 1 || len(plan.Stay) != 0 {
		t.Fatalf("plan %+v %v", plan, err)
	}
	if plan.FreedBytes != local.size || plan.Switch[0].From == "" || plan.Switch[0].Compare != "lower" {
		t.Errorf("plan %+v", plan)
	}

	// Only the confirmed episodes move, though it's a worse release.
	sum, err := r.c.PickFromTorBox(r.ctx, low, []debrid.RowRef{row(1), row(2)})
	if err != nil || sum.Switched != 2 || sum.Linked != 0 || sum.Replaced != 0 || sum.Stayed != 0 {
		t.Fatalf("switch %+v %v", sum, err)
	}
	r.d.WaitCleanup()
	for e, want := range map[int]big{1: second[1], 2: second[2], 3: first[3]} {
		has, path, source, _ := r.epRecord(t, s.ID, 1, e)
		if has != 1 || source != "debrid" || !debridpath.IsLink(path) || !want.at(path) {
			t.Errorf("E%02d: %d %q %s", e, has, path, source)
		}
	}
	if has, path, source, _ := r.epRecord(t, s.ID, 1, 4); has != 1 || path != localPath || source != "local" || !local.at(path) {
		t.Errorf("the local file was touched: %q %s", path, source)
	}
	if got := links(t, r.tv); len(got) != 3 {
		t.Errorf("an old link was left behind: %v", got)
	}
	assertLayout(t, before, nil, r.tv, r.movies)
	status := func(id string) (st string) {
		_ = r.c.db.QueryRow(`SELECT status FROM debrid_items WHERE remote_id = ?`, id).Scan(&st)
		return
	}
	if st := status("701"); st != "ok" {
		t.Errorf("the first release is still used by E03: %q", st)
	}

	// Switched back again, the way a change of mind goes.
	sum, err = r.c.PickFromTorBox(r.ctx, seriesRel(s.ID, 1, lightsPack), []debrid.RowRef{row(1), row(2)})
	if err != nil || sum.Switched != 2 {
		t.Fatalf("switch back %+v %v", sum, err)
	}
	if _, path, _, _ := r.epRecord(t, s.ID, 1, 1); !first[1].at(path) {
		t.Errorf("E01 isn't back on the first release: %q", path)
	}
	assertLayout(t, before, nil, r.tv, r.movies)
}

// A served double episode goes whole or not at all: a pack with a file for each half would
// leave one half's record on the other's file.
func TestPickSwitchKeepsADoubleEpisode(t *testing.T) {
	r := newEquivRig(t)
	s := r.addShow(t)
	both := bigMedia(101, 50)
	r.cachePack(t, lightsPack, "701", packFile{sn: 1, e: 1, copy: &both, name: "Lights.S01E01E02.1080p.WEB-DL.x264-GRP.mkv"})
	r.lowPack(t, "702", 1, 2)
	r.tb.ids = []string{"701", "702"}
	rows := []debrid.RowRef{epRow(t, r, s.ID, 1, 1), epRow(t, r, s.ID, 1, 2)}
	if _, err := r.c.PickFromTorBox(r.ctx, seriesRel(s.ID, 1, lightsPack), rows); err != nil {
		t.Fatal(err)
	}
	_, p1, _, _ := r.epRecord(t, s.ID, 1, 1)
	_, p2, _, _ := r.epRecord(t, s.ID, 1, 2)
	if p1 == "" || p1 != p2 {
		t.Fatalf("setup: %q %q", p1, p2)
	}
	plan, err := r.c.PickPlanFor(r.ctx, seriesRel(s.ID, 1, lightsLower), nil)
	if err != nil || plan.Usable || len(plan.Switch) != 0 || len(plan.Stay) != 1 {
		t.Fatalf("plan %+v %v", plan, err)
	}
	if _, err := r.c.PickFromTorBox(r.ctx, seriesRel(s.ID, 1, lightsLower), rows); err == nil {
		t.Error("the double episode was split")
	}
	if !both.at(p1) {
		t.Error("the double episode's link moved")
	}
}

// A film switches too, to a lower resolution when that's what the admin picked.
func TestPickSwitchesAServedFilm(t *testing.T) {
	r := newEquivRig(t)
	low := "Heat.1995.480p.DVDRip.x264-LOW"
	a, b := bigMedia(2, 100), bigMedia(3, 100)
	for _, x := range []struct {
		title, id string
		c         big
	}{{heatAlt, "601", a}, {low, "602", b}} {
		name := x.title + "/" + x.title + ".mkv"
		r.tb.cache(x.title, tbFile(name, x.c.size))
		x.c.put(t, filepath.Join(r.mnt.Arrmada, x.id, filepath.FromSlash(name)))
	}
	r.tb.ids = []string{"601", "602"}
	before := libraryHashes(t, r.movies, r.tv)
	rows := []debrid.RowRef{{Kind: debrid.RowMovie, ID: r.movieID}}
	if sum, err := r.c.PickFromTorBox(r.ctx, movieRel(r.movieID, heatAlt), rows); err != nil || sum.Linked != 1 {
		t.Fatalf("%+v %v", sum, err)
	}
	if sum, err := r.c.PickFromTorBox(r.ctx, movieRel(r.movieID, low), rows); err != nil || sum.Switched != 1 {
		t.Fatalf("%+v %v", sum, err)
	}
	r.d.WaitCleanup()
	has, path, source, _ := r.movieRow(t)
	if has != 1 || source != "debrid" || !b.at(path) {
		t.Errorf("row %d %q %s", has, path, source)
	}
	if got := links(t, r.movies); len(got) != 1 {
		t.Errorf("links %v", got)
	}
	assertLayout(t, before, nil, r.movies, r.tv)
}
