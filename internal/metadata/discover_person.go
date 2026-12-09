package metadata

import (
	"context"
	"encoding/json"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// A person's page on Discover: who they are and what they've made. Person credits are
// where adult titles most often leak (an actor's early work, a performer's catalogue), so
// every credit goes through toItem like every other card, and a person TMDB flags adult
// is not found at all.

// DiscoverPeople is the optional capability behind person pages.
type DiscoverPeople interface {
	Person(ctx context.Context, id int) (*Person, error)
}

// Person is one person's page.
type Person struct {
	ID                 int            `json:"id"`
	Name               string         `json:"name"`
	Biography          string         `json:"biography,omitempty"`
	ProfileURL         string         `json:"profile_url,omitempty"`
	Birthday           string         `json:"birthday,omitempty"`
	PlaceOfBirth       string         `json:"place_of_birth,omitempty"`
	KnownForDepartment string         `json:"known_for_department,omitempty"`
	Credits            []DiscoverItem `json:"credits"`
	// Adult is TMDB's flag; such a person is ErrNotFound, never shown. Serialised only so
	// the disk cache keeps it.
	Adult bool `json:"adult,omitempty"`
}

const (
	personTTL = 24 * time.Hour
	// personMaxCredits only bounds a pathological answer (a cameo machine with thousands of
	// rows). It is far above any real filmography, so no real credit is hidden by it; the
	// page itself shows a first screenful and the rest behind "Show all".
	personMaxCredits = 2000
	// personCacheKey is versioned: v1 answers were trimmed by a vote floor and a 200 cap
	// (#142), so they must not be served once this ships.
	personCacheKey = "tmdb:person:v2:"
)

// personCrewJobs are the crew credits a filmography lists: what they directed, created or
// wrote. Producing and the technical jobs are not their filmography.
var personCrewJobs = map[string]bool{"Director": true, "Creator": true, "Writer": true, "Screenplay": true}

// Person fetches a person with their combined movie and TV credits. Kept for a day (stale
// served while it refreshes). An adult person is ErrNotFound.
func (t *TMDB) Person(ctx context.Context, id int) (*Person, error) {
	if id <= 0 {
		return nil, ErrNotFound
	}
	p, err := swr(ctx, t.disk, personCacheKey+strconv.Itoa(id), personTTL, func(ctx context.Context) (*Person, error) {
		q := url.Values{}
		q.Set("append_to_response", "combined_credits,external_ids")
		body, err := t.get(ctx, "/person/"+strconv.Itoa(id), q)
		if err != nil {
			return nil, err
		}
		return parsePerson(body, t.genreNames(ctx))
	})
	if err != nil {
		return nil, err
	}
	if p == nil || p.Adult {
		return nil, ErrNotFound
	}
	return p, nil
}

// talkNewsGenres are TMDB's Talk and News TV genres. A person's guest spot on a talk show
// or a news broadcast is an appearance, not their work, so it's left off the filmography;
// hosting one, or playing a part in one, is kept. Soaps are acting work and always kept.
var talkNewsGenres = map[int]bool{10767: true, 10763: true}

// isSelfAppearance reports a cast row on a talk or news show where they appear as
// themselves (TMDB's "Self", "Himself", "Self - Guest", ...) rather than as its host.
func isSelfAppearance(genreIDs []int, character string) bool {
	talkNews := false
	for _, g := range genreIDs {
		talkNews = talkNews || talkNewsGenres[g]
	}
	if !talkNews {
		return false
	}
	c := strings.ToLower(strings.TrimSpace(character))
	if strings.Contains(c, "host") || strings.Contains(c, "presenter") || strings.Contains(c, "anchor") {
		return false
	}
	if c == "" {
		return true
	}
	for _, p := range []string{"self", "himself", "herself", "themselves", "themself", "guest"} {
		if strings.HasPrefix(c, p) {
			return true
		}
	}
	return false
}

// parsePerson maps TMDB's /person answer: every cast credit plus what they directed,
// created or wrote, one card per title, most popular first (the page's "Known for"; the
// filmography sorts by date itself). Unlike browse rows there is no vote floor: a small
// regional film with three votes is still their work (#142), and a posterless credit gets
// the card's placeholder. Still dropped: adult rows and adult titles (toItem's always-on
// filter), untitled rows, and guest spots on talk and news shows.
func parsePerson(body []byte, genres map[int]string) (*Person, error) {
	var raw struct {
		ID                 int    `json:"id"`
		Name               string `json:"name"`
		Biography          string `json:"biography"`
		ProfilePath        string `json:"profile_path"`
		Birthday           string `json:"birthday"`
		PlaceOfBirth       string `json:"place_of_birth"`
		KnownForDepartment string `json:"known_for_department"`
		Adult              bool   `json:"adult"`
		CombinedCredits    struct {
			Cast []struct {
				tmdbDiscoverItem
				Character string `json:"character"`
			} `json:"cast"`
			Crew []struct {
				tmdbDiscoverItem
				Job string `json:"job"`
			} `json:"crew"`
		} `json:"combined_credits"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, err
	}
	p := &Person{
		ID: raw.ID, Name: raw.Name, Biography: raw.Biography, Birthday: raw.Birthday, PlaceOfBirth: raw.PlaceOfBirth,
		KnownForDepartment: raw.KnownForDepartment, Adult: raw.Adult, Credits: []DiscoverItem{},
	}
	if raw.ProfilePath != "" {
		p.ProfileURL = tmdbProfileBase + raw.ProfilePath
	}
	if raw.Adult {
		return p, nil // nothing else is kept for an adult person
	}
	var rows []tmdbDiscoverItem
	for _, c := range raw.CombinedCredits.Cast {
		if !isSelfAppearance(c.GenreIDs, c.Character) {
			rows = append(rows, c.tmdbDiscoverItem)
		}
	}
	for _, c := range raw.CombinedCredits.Crew {
		if personCrewJobs[c.Job] {
			rows = append(rows, c.tmdbDiscoverItem)
		}
	}
	type ranked struct {
		item  DiscoverItem
		pop   float64
		votes int
	}
	seen := map[string]int{}
	var list []ranked
	for _, r := range rows {
		di, ok := r.card("", false)
		if !ok {
			continue
		}
		k := di.MediaType + ":" + strconv.Itoa(di.TMDBID)
		if i, dup := seen[k]; dup {
			list[i].pop = max(list[i].pop, r.Popularity)
			list[i].votes = max(list[i].votes, r.VoteCount)
			continue
		}
		di.Genres = genreLabels(r.GenreIDs, genres)
		seen[k] = len(list)
		list = append(list, ranked{item: di, pop: r.Popularity, votes: r.VoteCount})
	}
	sort.SliceStable(list, func(i, j int) bool {
		if list[i].pop != list[j].pop {
			return list[i].pop > list[j].pop
		}
		return list[i].votes > list[j].votes
	})
	for _, r := range list {
		if len(p.Credits) >= personMaxCredits {
			break
		}
		p.Credits = append(p.Credits, r.item)
	}
	return p, nil
}
