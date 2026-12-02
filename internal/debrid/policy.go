package debrid

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// Request policy (Phase 3): when a request may go to TorBox.
//
// Each quality profile has a policy, and a film or show can be kept local whatever its
// profile says. Every read here is made only while the switch is On or Paused; the
// grabbing side asks RequestsOn first, which is On only.

// Policy is a quality profile's TorBox policy.
type Policy string

// The policies.
const (
	// PolicyPrefer takes the best cached release that meets the profile (the default).
	PolicyPrefer Policy = "prefer"
	// PolicyBest uses TorBox only when the release Arrmada would pick anyway is cached.
	PolicyBest Policy = "best"
	// PolicyNever always downloads locally.
	PolicyNever Policy = "never"
)

// ParsePolicy reads a stored or requested policy; ok is false for anything unknown.
func ParsePolicy(s string) (Policy, bool) {
	switch p := Policy(strings.ToLower(strings.TrimSpace(s))); p {
	case PolicyPrefer, PolicyBest, PolicyNever:
		return p, true
	}
	return PolicyPrefer, false
}

// Media kinds a title can be kept local for.
const (
	MediaMovie  = "movie"
	MediaSeries = "series"
)

// ErrBadPolicy is a policy that isn't prefer, best or never.
var ErrBadPolicy = errors.New("unknown policy; use prefer, best or never")

// Policy is profile's policy: PolicyPrefer when none is saved, PolicyNever when it can't be
// read. Off, it's PolicyNever and nothing is read.
func (s *Service) Policy(ctx context.Context, profile string) Policy {
	if !s.Active(ctx) {
		return PolicyNever
	}
	var raw string
	err := s.DB.QueryRowContext(ctx, `SELECT policy FROM debrid_policies WHERE profile = ?`, profile).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return PolicyPrefer
	}
	if err != nil {
		// An unreadable answer is Never: nothing new goes to TorBox on a guess.
		return PolicyNever
	}
	p, ok := ParsePolicy(raw)
	if !ok {
		return PolicyNever
	}
	return p
}

// Policies is every saved policy by profile reference. Profiles not listed are prefer.
func (s *Service) Policies(ctx context.Context) (map[string]Policy, error) {
	if !s.Active(ctx) {
		return nil, ErrOff
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT profile, policy FROM debrid_policies`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]Policy{}
	for rows.Next() {
		var ref, raw string
		if err := rows.Scan(&ref, &raw); err != nil {
			return nil, err
		}
		p, _ := ParsePolicy(raw)
		out[ref] = p
	}
	return out, rows.Err()
}

// SetPolicy saves profile's policy. Prefer, the default, is stored as no row.
func (s *Service) SetPolicy(ctx context.Context, profile, policy string) error {
	if !s.Active(ctx) {
		return ErrOff
	}
	profile = strings.TrimSpace(profile)
	if profile == "" {
		return errors.New("no quality profile named")
	}
	p, ok := ParsePolicy(policy)
	if !ok {
		return ErrBadPolicy
	}
	if p == PolicyPrefer {
		_, err := s.DB.ExecContext(ctx, `DELETE FROM debrid_policies WHERE profile = ?`, profile)
		return err
	}
	_, err := s.DB.ExecContext(ctx, `INSERT INTO debrid_policies (profile, policy) VALUES (?, ?)
		ON CONFLICT(profile) DO UPDATE SET policy = excluded.policy`, profile, string(p))
	return err
}

// KeepLocal reports whether a film or show is kept local ("never TorBox"). Off, it's true
// and nothing is read.
func (s *Service) KeepLocal(ctx context.Context, media string, id int64) bool {
	if !s.Active(ctx) {
		return true
	}
	var one int
	err := s.DB.QueryRowContext(ctx, `SELECT 1 FROM debrid_keep_local WHERE media = ? AND title_id = ?`, media, id).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false
	}
	// An unreadable answer keeps it local: nothing new goes to TorBox on a guess.
	return true
}

// SetKeepLocal keeps a film or show local, or lets it use TorBox again.
func (s *Service) SetKeepLocal(ctx context.Context, media string, id int64, keep bool) error {
	if !s.Active(ctx) {
		return ErrOff
	}
	table := map[string]string{MediaMovie: "movies", MediaSeries: "series"}[media]
	if table == "" || id <= 0 {
		return fmt.Errorf("%w: no film or show named", ErrNotFound)
	}
	var one int
	if err := s.DB.QueryRowContext(ctx, `SELECT 1 FROM `+table+` WHERE id = ?`, id).Scan(&one); errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	if keep {
		_, err := s.DB.ExecContext(ctx, `INSERT OR IGNORE INTO debrid_keep_local (media, title_id) VALUES (?, ?)`, media, id)
		return err
	}
	res, err := s.DB.ExecContext(ctx, `DELETE FROM debrid_keep_local WHERE media = ? AND title_id = ?`, media, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		// Back in the search for other releases at once, among the never-searched: an old
		// stamp from before it was kept local doesn't hold it back.
		s.forgetSearches(ctx, media, id)
	}
	return nil
}

// TitleServed reports whether any file of a film or show is served from TorBox. Off, it's
// false and nothing is read.
func (s *Service) TitleServed(ctx context.Context, media string, id int64) bool {
	if !s.Active(ctx) || id <= 0 {
		return false
	}
	var q string
	switch media {
	case MediaMovie:
		q = `SELECT EXISTS (SELECT 1 FROM movies WHERE id = ? AND source = 'debrid')
			OR EXISTS (SELECT 1 FROM movie_versions WHERE movie_id = ? AND source = 'debrid')`
	case MediaSeries:
		q = `SELECT EXISTS (SELECT 1 FROM episodes WHERE series_id = ? AND source = 'debrid') AND ? > 0`
	default:
		return false
	}
	var yes bool
	if err := s.DB.QueryRowContext(ctx, q, id, id).Scan(&yes); err != nil {
		return false
	}
	return yes
}
