package insights

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/tristenlammi/arrmada/internal/apikeys"
	"github.com/tristenlammi/arrmada/internal/jellyfinsvc"
	"github.com/tristenlammi/arrmada/internal/settings"
	"github.com/tristenlammi/arrmada/internal/silo"
)

// Silo's live plays (its own admin API, internal/silo/testdata) through the Silo mapping: a
// play is recorded under the title's Jellyfin-compatible id and the viewer's
// Jellyfin-compatible user id, the same ids the index, posters and sign-in links use.
func TestSiloSessionMapping(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "silo", "testdata", "admin_sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	var page struct{ Items []silo.Session }
	if err := json.Unmarshal(b, &page); err != nil {
		t.Fatal(err)
	}
	movie, ok := siloSession(page.Items[0])
	if !ok {
		t.Fatal("movie not mapped")
	}
	if movie.RatingKey != "02c00103db0400000000000000000000" || movie.Thumb != "jellyfin:/Items/02c00103db0400000000000000000000/Images/Primary" || !IsServerImage(movie.Thumb) {
		t.Errorf("movie item = %q / %q", movie.RatingKey, movie.Thumb)
	}
	if movie.UserID != "cdecd61de297513cac530600cddb4105" || movie.UserName != "alice" || movie.Type != "movie" || movie.Title != "The Matrix" {
		t.Errorf("movie viewer = %+v", movie)
	}
	if movie.DurationMS != 8_184_000 || movie.OffsetMS != 1_150_500 || movie.State != "playing" || movie.Transcoding || movie.Decision() != "direct_play" {
		t.Errorf("movie play = %+v", movie)
	}
	if movie.SrcBitrate != 18200 || movie.Bandwidth != 18200 || movie.SrcResolution != streamRes(2160) || movie.SrcVideoCodec != "hevc" || movie.Device != "Firefox on Linux" || movie.Product != "Silo Web" {
		t.Errorf("movie source = %+v", movie)
	}
	if movie.SessionKey != "jellyfin:silo-4011" {
		t.Errorf("session key = %q", movie.SessionKey)
	}

	ep, ok := siloSession(page.Items[1])
	if !ok {
		t.Fatal("episode not mapped")
	}
	if ep.UserID != "687e9c13ba9e577e84693bf6a4a879c9" || ep.UserName != "alice (Kids)" {
		t.Errorf("episode viewer = %q %q", ep.UserID, ep.UserName)
	}
	if ep.RatingKey != "02c3030691b407010100000000000000" || ep.ShowRatingKey != "02c1030691b407000000000000000000" || ep.ShowThumb != JellyfinItemImage("02c1030691b407000000000000000000") {
		t.Errorf("episode items = %q / %q / %q", ep.RatingKey, ep.ShowRatingKey, ep.ShowThumb)
	}
	if ep.ShowTitle != "Game of Thrones" || ep.Title != "Winter Is Coming" || ep.SeasonNum != 1 || ep.Index != 1 || ep.SeasonName != "Season 1" || ep.State != "paused" {
		t.Errorf("episode = %+v", ep)
	}
	if !ep.Transcoding || ep.VideoDecision != "transcode" || ep.AudioDecision != "transcode" || !ep.TranscodeHW || ep.HWTitle != "vaapi" || ep.Bandwidth != 6000 || ep.TranscodeCont != "mpegts" || ep.StreamAudioCodec != "aac" {
		t.Errorf("episode transcode = %+v", ep)
	}
	if ep.Platform != "Infuse" || ep.Address != "203.0.113.9" {
		t.Errorf("episode client = %q %q", ep.Platform, ep.Address)
	}

	// Audiobooks aren't Insights' to record.
	if _, ok := siloSession(silo.Session{SessionID: "1", MediaItemID: "local-0123456789abcdef0123456789ab", MediaType: "audiobook"}); ok {
		t.Error("audiobook recorded")
	}
	// A title whose id doesn't translate keeps a key Plex can never match, and no poster.
	odd, ok := siloSession(silo.Session{SessionID: "2", MediaItemID: "18734567", MediaType: "movie"})
	if !ok || odd.RatingKey != "silo-18734567" || odd.Thumb != "" || !isServerKey(odd.RatingKey) {
		t.Errorf("odd = %+v", odd)
	}
	var svc Service
	it := LibraryItem{RatingKey: odd.RatingKey}
	svc.identify(&it)
	if it.TMDB != 0 {
		t.Errorf("identified %+v", it)
	}

	// The remaining play methods.
	for method, want := range map[string][2]string{"direct_stream": {"copy", "transcode"}, "remux": {"copy", "copy"}} {
		s, _ := siloSession(silo.Session{SessionID: "3", MediaItemID: "movie-tmdb-603", MediaType: "movie", EffectiveMethod: method})
		if !s.Transcoding || s.VideoDecision != want[0] || s.AudioDecision != want[1] || s.TranscodeHW {
			t.Errorf("%s = %+v", method, s)
		}
	}
}

func TestSiloViewerName(t *testing.T) {
	for in, want := range map[[2]string]string{{"alice", ""}: "alice", {"alice", "Alice"}: "alice", {"alice", "Kids"}: "alice (Kids)", {"", "Kids"}: "Kids"} {
		if got := siloViewerName(in[0], in[1]); got != want {
			t.Errorf("siloViewerName(%v) = %q, want %q", in, got, want)
		}
	}
}

// A Silo connection watched end to end: the Activity view reads Silo's own admin sessions
// (both pages, the audiobook left out), and the people sync lists every profile of every
// enabled account.
func TestSiloActivityAndPeople(t *testing.T) {
	ctx := context.Background()
	svc := newTestService(t)
	sessions, page2 := siloFixture(t, "admin_sessions.json"), siloFixture(t, "admin_sessions_page2.json")
	users, profiles := siloFixture(t, "admin_users.json"), siloFixture(t, "admin_profiles.json")
	native := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sa_key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/v2/admin/sessions":
			if r.URL.Query().Get("cursor") != "" {
				_, _ = w.Write(page2)
				return
			}
			_, _ = w.Write(sessions)
		case "/api/v2/admin/users":
			_, _ = w.Write(users)
		case "/api/v2/admin/users/1/profiles", "/api/v2/admin/users/7/profiles":
			_, _ = w.Write(profiles)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(native.Close)
	set := settings.NewService(svc.repo.db)
	svc.settings = set
	jf := jellyfinsvc.New(jellyfinsvc.Options{Settings: set, Keys: fakeKeys{apikeys.Jellyfin: "sa_key"}, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	for k, v := range map[string]string{jellyfinsvc.KeyURL: "http://127.0.0.1:1", jellyfinsvc.KeyServerKind: "silo"} {
		if err := set.Set(ctx, k, v); err != nil {
			t.Fatal(err)
		}
	}
	svc.SetJellyfin(jf)

	// No Silo address yet: nothing to read, and no error either.
	act, err := svc.Activity(ctx, ServerJellyfin)
	if err != nil || len(act.Streams) != 0 {
		t.Fatalf("without a silo address = %+v, %v", act.Streams, err)
	}

	if err := set.Set(ctx, jellyfinsvc.KeySiloURL, native.URL); err != nil {
		t.Fatal(err)
	}
	act, err = svc.Activity(ctx, ServerJellyfin)
	if err != nil || len(act.Streams) != 2 || len(act.Errors) != 0 {
		t.Fatalf("streams = %+v, errors %v, %v", act.Streams, act.Errors, err)
	}
	byTitle := map[string]Stream{}
	for _, st := range act.Streams {
		byTitle[st.Title] = st
	}
	if m := byTitle["The Matrix"]; m.Server != ServerJellyfin || m.Location != "lan" || m.Decision != "direct_play" || m.UserID != "cdecd61de297513cac530600cddb4105" {
		t.Errorf("movie = %+v", m)
	}
	if e := byTitle["Winter Is Coming"]; e.Location != "wan" || e.Decision != "transcode" || e.State != "paused" {
		t.Errorf("episode = %+v", e)
	}

	// People: the owner's and alice's profiles; bob's account is disabled.
	src := svc.jfw.Load().src
	src.syncSiloUsers(ctx)
	people, err := svc.Users(ctx, ServerJellyfin)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]string{}
	for _, p := range people {
		names[p.ID] = p.Username
	}
	if len(names) != 4 || names["cdecd61de297513cac530600cddb4105"] != "alice" || names["687e9c13ba9e577e84693bf6a4a879c9"] != "alice (Kids)" || names["b5139815f6695bca89c5d671aaa7e06c"] != "owner" {
		t.Errorf("people = %v", names)
	}
}

func siloFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "silo", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}
