package metadata

import (
	"context"
	"testing"
)

// #159: the Discover sheet's episode length and next episode.
func TestSeriesDetailEpisodeFacts(t *testing.T) {
	tm, _ := fakeTMDB(t, `{"id":7,"name":"Show","episode_run_time":[],"last_episode_to_air":{"runtime":47},
		"next_episode_to_air":{"season_number":3,"episode_number":2,"air_date":"2027-01-09"},
		"seasons":[{"season_number":0,"episode_count":4},{"season_number":1,"episode_count":8},{"season_number":2,"episode_count":10}]}`)
	d, err := tm.MediaDetails(context.Background(), "series", 7)
	if err != nil {
		t.Fatal(err)
	}
	if d.EpisodeRuntime != 47 || d.NextEpisode == nil || *d.NextEpisode != (EpisodeDate{Season: 3, Episode: 2, AirDate: "2027-01-09"}) {
		t.Errorf("runtime %d, next %+v", d.EpisodeRuntime, d.NextEpisode)
	}
	if len(d.Seasons) != 2 {
		t.Errorf("seasons = %+v, want the specials left out", d.Seasons)
	}
	tm, _ = fakeTMDB(t, `{"id":8,"name":"Old","episode_run_time":[25,30],"next_episode_to_air":null}`)
	if d, err = tm.MediaDetails(context.Background(), "series", 8); err != nil || d.EpisodeRuntime != 25 || d.NextEpisode != nil {
		t.Errorf("%+v, %v", d, err)
	}
}
