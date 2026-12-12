package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tristenlammi/arrmada/internal/auth"
	"github.com/tristenlammi/arrmada/internal/automation"
	"github.com/tristenlammi/arrmada/internal/jobs"
	"github.com/tristenlammi/arrmada/internal/movies"
	"github.com/tristenlammi/arrmada/internal/scheduler"
	"github.com/tristenlammi/arrmada/internal/series"
)

// The sidebar's running-jobs list reads GET /api/v1/jobs?status=queued,running&tasks=1:
// each row names its kind in words and the title it's for (linked), in the one request;
// several statuses pass through; the scheduled tasks running now ride along on request.

type namedJobsOut struct {
	Jobs  []namedJob    `json:"jobs"`
	Tasks []runningTask `json:"tasks"`
}

func TestJobListNamesTitlesAndKinds(t *testing.T) {
	fj := &listJobs{}
	var sr *series.Service
	s := newRouteServer(t, func(d *Deps) {
		d.Jobs = fj
		d.Movies = movies.NewService(d.Store.DB(), nil, nil, t.TempDir(), "", nil, d.Log)
		sr = series.NewService(d.Store.DB(), nil, t.TempDir(), d.Log)
		d.Series = sr
	})
	_, mgr := s.user(t, "sam", auth.RoleManager)
	ctx := context.Background()
	m, err := movies.NewRepo(s.st.DB()).Create(ctx, movies.Movie{TMDBID: 1, Title: "Arrival", Year: 2016, Monitored: true, MinAvailability: "announced"})
	if err != nil {
		t.Fatal(err)
	}
	show, err := series.NewRepo(s.st.DB()).Create(ctx, series.Series{TMDBID: 1399, Title: "Lights", Year: 2019, Monitored: true})
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Now().Add(-time.Minute)
	fj.rows = []jobs.Job{
		{ID: 4, Kind: "debrid.torbox_pick", Target: jobTarget("series", show.ID), Status: jobs.StatusRunning, Progress: 0.125, Message: "File 41 of 327", StartedAt: &t0},
		{ID: 3, Kind: "movie.search", Target: jobTarget("movie", m.ID), Status: jobs.StatusQueued},
		{ID: 2, Kind: "debrid.delete_local_bulk", Target: "movie:selection", Status: jobs.StatusRunning, StartedAt: &t0},
		{ID: 1, Kind: "weird.thing_here", Target: "all", Status: jobs.StatusRunning, StartedAt: &t0},
	}

	rec := s.do("GET", "/api/v1/jobs?status=queued,running&tasks=1&limit=100", mgr)
	if rec.Code != http.StatusOK {
		t.Fatalf("HTTP %d %s", rec.Code, rec.Body)
	}
	if !slices.Equal(fj.got.Statuses, []string{"queued", "running"}) || fj.got.Status != "" || fj.got.Limit != 100 {
		t.Errorf("filter passed on = %+v", fj.got)
	}
	var out namedJobsOut
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || len(out.Jobs) != 4 {
		t.Fatalf("decode: %v (%s)", err, rec.Body)
	}
	if out.Tasks == nil {
		t.Error(`?tasks=1 should answer "tasks" (an empty list with no scheduler)`)
	}
	pick, search, bulk, odd := out.Jobs[0], out.Jobs[1], out.Jobs[2], out.Jobs[3]
	if pick.Label != "Take from TorBox" || pick.Title != "Lights" || pick.TitlePath != fmt.Sprintf("/series/%d", show.ID) ||
		pick.Message != "File 41 of 327" || pick.Progress != 0.125 || pick.StartedAt == nil || pick.ID != 4 {
		t.Errorf("pick row = %+v", pick)
	}
	if search.Label != "Search for a movie" || search.Title != "Arrival (2016)" || search.TitlePath != fmt.Sprintf("/movies/%d", m.ID) || search.Status != jobs.StatusQueued {
		t.Errorf("search row = %+v", search)
	}
	if bulk.Label != "Delete (Locally) on a selection" || bulk.Title != "" || bulk.TitlePath != "" {
		t.Errorf("bulk row = %+v", bulk)
	}
	if odd.Label != "Weird thing here" || odd.Title != "" {
		t.Errorf("unknown kind row = %+v", odd)
	}

	// One status stays the single-status filter; no ?tasks, no "tasks".
	rec = s.do("GET", "/api/v1/jobs?status=running", mgr)
	if fj.got.Status != "running" || len(fj.got.Statuses) != 0 {
		t.Errorf("single status filter = %+v", fj.got)
	}
	var raw map[string]json.RawMessage
	_ = json.Unmarshal(rec.Body.Bytes(), &raw)
	if _, ok := raw["tasks"]; ok {
		t.Error("tasks answered without ?tasks=1")
	}

	// Staff only, as before.
	_, req := s.user(t, "kid", auth.RoleRequester)
	if rec := s.do("GET", "/api/v1/jobs?status=running", req); rec.Code != http.StatusForbidden {
		t.Errorf("requester: HTTP %d, want 403", rec.Code)
	}
}

// GET /api/v1/jobs/{id} is named the same way: the sidebar reads a job it first heard of
// on the socket (job.updated carries no title) through it.
func TestGetJobIsNamed(t *testing.T) {
	fj := newFakeJobs(false)
	s := newRouteServer(t, func(d *Deps) {
		d.Jobs = fj
		d.Movies = movies.NewService(d.Store.DB(), nil, nil, t.TempDir(), "", nil, d.Log)
	})
	_, mgr := s.user(t, "sam", auth.RoleManager)
	m, err := movies.NewRepo(s.st.DB()).Create(context.Background(), movies.Movie{TMDBID: 1, Title: "Arrival", Year: 2016, Monitored: true, MinAvailability: "announced"})
	if err != nil {
		t.Fatal(err)
	}
	id, _, _ := fj.Submit(context.Background(), jobs.Spec{Kind: "debrid.delete_local", Target: jobTarget("movie", m.ID)})
	rec := s.do("GET", fmt.Sprintf("/api/v1/jobs/%d", id), mgr)
	var j namedJob
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &j) != nil {
		t.Fatalf("HTTP %d %s", rec.Code, rec.Body)
	}
	if j.ID != id || j.Label != "Delete (Locally)" || j.Title != "Arrival (2016)" || j.TitlePath != fmt.Sprintf("/movies/%d", m.ID) || j.Status != jobs.StatusQueued {
		t.Errorf("job = %+v", j)
	}
}

// ?tasks=1 lists the scheduled tasks running now that task.started announces: visible,
// a minute or more apart, not a Run now (that is a job, listed with the jobs).
func TestJobListRunningTasks(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	sched := scheduler.New(log)
	release := make(chan struct{})
	block := func(ctx context.Context) error {
		select {
		case <-release:
		case <-ctx.Done():
		}
		return nil
	}
	sched.Register("refresh-books", 6*time.Hour, true, block, scheduler.Label("Refresh books"))
	sched.Register("import-books", 30*time.Second, true, block, scheduler.Label("Import finished books"))
	sched.Register("secret", time.Hour, true, block, scheduler.Hidden())
	sched.Register("idle", time.Hour, false, block)
	ctx, cancel := context.WithCancel(context.Background())
	sched.Start(ctx)
	t.Cleanup(func() {
		close(release)
		cancel()
		sched.Wait()
	})
	deadline := time.Now().Add(5 * time.Second)
	for {
		a, _ := sched.Status("refresh-books")
		b, _ := sched.Status("import-books")
		if a.Running && b.Running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the tasks never started")
		}
		time.Sleep(5 * time.Millisecond)
	}
	s := newRouteServer(t, func(d *Deps) {
		d.Jobs = &listJobs{}
		d.Scheduler = sched
	})
	_, mgr := s.user(t, "sam", auth.RoleManager)
	rec := s.do("GET", "/api/v1/jobs?status=queued,running&tasks=1", mgr)
	var out namedJobsOut
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
		t.Fatalf("HTTP %d %s", rec.Code, rec.Body)
	}
	if len(out.Tasks) != 1 || out.Tasks[0].Name != "refresh-books" || out.Tasks[0].Label != "Refresh books" || out.Tasks[0].StartedAt == nil {
		t.Errorf("tasks = %+v, want only the six-hourly Refresh books", out.Tasks)
	}
}

// The file-by-file runs' time limit grows with the files: 4 h at least, 3 min a file, 48 h
// at most.
func TestDebridFileRunTimeout(t *testing.T) {
	for _, c := range []struct {
		files int
		want  time.Duration
	}{
		{-1, 4 * time.Hour},
		{0, 4 * time.Hour},
		{1, 4 * time.Hour},
		{80, 4 * time.Hour},
		{81, 81 * 3 * time.Minute},
		{327, 327 * 3 * time.Minute}, // a complete series: 16 h 21 min
		{960, 48 * time.Hour},
		{5000, 48 * time.Hour},
	} {
		if got := debridFileRunTimeout(c.files); got != c.want {
			t.Errorf("debridFileRunTimeout(%d) = %v, want %v", c.files, got, c.want)
		}
	}
}

// The job's bar and message as a run moves file by file, and title by title in bulk.
func TestFileRunProgressMessages(t *testing.T) {
	near := func(a, b float64) bool { return math.Abs(a-b) < 1e-9 }
	p := &jobs.Progress{}
	fp := fileProgress(p)
	fp(40, 327)
	if pct, msg := p.Snapshot(); !near(pct, 40.0/327) || msg != "File 41 of 327" {
		t.Errorf("file 41 of 327: %v %q", pct, msg)
	}
	fp(327, 327)
	if pct, msg := p.Snapshot(); pct != 1 || msg != "Finishing up" {
		t.Errorf("all done: %v %q", pct, msg)
	}

	p = &jobs.Progress{}
	b := &bulkProgress{p: p}
	b.title(2, 10, "Lights")
	if pct, msg := p.Snapshot(); !near(pct, 0.2) || msg != "Lights · title 3 of 10" {
		t.Errorf("title 3: %v %q", pct, msg)
	}
	b.file(40, 327)
	if pct, msg := p.Snapshot(); !near(pct, 0.2+40.0/327/10) || msg != "Lights · title 3 of 10 · file 41 of 327" {
		t.Errorf("title 3, file 41: %v %q", pct, msg)
	}
	b.title(3, 10, "Heat (1995)") // the next title starts its files afresh
	if _, msg := p.Snapshot(); msg != "Heat (1995) · title 4 of 10" {
		t.Errorf("title 4: %q", msg)
	}
	b.title(10, 10, "")
	if pct, msg := p.Snapshot(); pct != 1 || msg != "Finishing up" {
		t.Errorf("bulk done: %v %q", pct, msg)
	}
}

// The jobs the routes submit carry the scaled limit: a show's Delete (Locally) counts its
// episode files (a double episode once), a TorBox pick its confirmed rows.
func TestDebridDeleteLocallyTimeoutScales(t *testing.T) {
	s, _, svc := newDebridServer(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	db := s.st.DB()
	sr := series.NewService(db, nil, t.TempDir(), log)
	coord := automation.New(movies.NewService(db, nil, nil, t.TempDir(), "", nil, log), nil, nil, nil, db, nil, log, "")
	coord.SetSeries(sr, nil)
	coord.SetDebrid(svc)
	fj := newFakeJobs(false)
	s.deps.Automation, s.deps.Series, s.deps.Jobs = coord, sr, fj
	s.h = New(s.deps).Handler
	_, admin := s.user(t, "admin", auth.RoleAdmin)
	if rec := s.doJSON("PUT", "/api/v1/debrid/key", admin, `{"value":"`+debridTestKey+`"}`); rec.Code != http.StatusOK {
		t.Fatal(rec.Body)
	}
	if rec := s.doJSON("PUT", "/api/v1/debrid", admin, `{"state":"on"}`); rec.Code != http.StatusOK {
		t.Fatal(rec.Body)
	}
	ctx := context.Background()
	repo := series.NewRepo(db)
	show, err := repo.Create(ctx, series.Series{TMDBID: 1399, Title: "Lights", Year: 2019, Monitored: true})
	if err != nil {
		t.Fatal(err)
	}
	// Three seasons of 40 episodes, each its own file, but S01E01 and S01E02 share one.
	var seasons []series.Season
	for sn := 1; sn <= 3; sn++ {
		season := series.Season{SeasonNumber: sn, Monitored: true}
		for e := 1; e <= 40; e++ {
			season.Episodes = append(season.Episodes, series.Episode{SeasonNumber: sn, EpisodeNumber: e, Monitored: true})
		}
		seasons = append(seasons, season)
	}
	if err := repo.InsertSeasons(ctx, show.ID, seasons); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE episodes SET has_file = 1, file_path = '/tv/Lights/S' || season_number || 'E' || episode_number || '.mkv' WHERE series_id = ?`, show.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE episodes SET file_path = '/tv/Lights/S1E1-E2.mkv' WHERE series_id = ? AND season_number = 1 AND episode_number IN (1, 2)`, show.ID); err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprintf("/api/v1/debrid/series/%d/delete-local", show.ID)
	for i, c := range []struct {
		body string
		want time.Duration
	}{
		{`{}`, 119 * 3 * time.Minute},   // every season: 120 episodes in 119 files
		{`{"season":2}`, 4 * time.Hour}, // 40 files: the floor
		{`{"season":1,"episode":2}`, 4 * time.Hour},
	} {
		rec := s.doJSON("POST", path, admin, c.body)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("%s: HTTP %d %s", c.body, rec.Code, rec.Body)
		}
		fj.mu.Lock()
		got := fj.submitted[len(fj.submitted)-1]
		delete(fj.active, got.Kind+"|"+got.Target) // the next body submits afresh
		fj.mu.Unlock()
		if got.Kind != "debrid.delete_local" || got.Timeout != c.want {
			t.Errorf("%d %s: %s with limit %v, want %v", i, c.body, got.Kind, got.Timeout, c.want)
		}
	}
}

// Every kind of job the code submits has words of its own (the sidebar and Recent jobs
// show them), rather than its key spelled out. Read from the source: a jobs.Spec's Kind.
func TestEveryJobKindHasALabel(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	kindRe := regexp.MustCompile(`Kind:\s*"([a-z]+\.[a-z_.-]+)"`)
	seen := map[string]string{}
	for _, dir := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return err
			}
			b, err := os.ReadFile(p)
			if err != nil || !bytes.Contains(b, []byte("jobs.Spec{")) {
				return err
			}
			for _, m := range kindRe.FindAllSubmatch(b, -1) {
				seen[string(m[1])] = p
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(seen) < 40 {
		t.Fatalf("found only %d job kinds in the source: is the pattern still right?", len(seen))
	}
	for _, k := range []string{reviewImportKind, downloadImportKind, scheduler.JobKind} {
		seen[k] = "httpapi/handimport.go"
	}
	for k, p := range seen {
		if !jobs.Labelled(k) {
			t.Errorf("job kind %q (%s) has no words in jobs.kindLabels (internal/jobs/labels.go)", k, p)
		}
	}
}
