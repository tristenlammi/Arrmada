package debrid

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// SettingStore is the settings persistence (settings.Service).
type SettingStore interface {
	Get(ctx context.Context, key, def string) string
	Set(ctx context.Context, key, value string) error
}

// KeyStore is where provider credentials live (apikeys.Store).
type KeyStore interface {
	Value(ctx context.Context, id string) string
	Set(ctx context.Context, id, value string) error
	Clear(ctx context.Context, id string) error
}

// Settings keys besides the switch. Both hold no secrets.
const (
	keyAccount   = "debrid.account"    // the last connection check (JSON)
	keyLastSweep = "debrid.last_sweep" // the last library cache sweep (JSON)
)

// Service is the debrid switch, the connection check and the cache indicator.
type Service struct {
	DB       *sql.DB
	Settings SettingStore
	Keys     KeyStore
	// Provider is the one client for the saved key (one rate limiter for every call).
	Provider Provider
	// ForKey makes a provider for a key typed but not saved, for the connection check.
	ForKey func(key string) Provider
	Log    *slog.Logger
	// Now is the clock (tests pin it).
	Now func() time.Time

	// sweepSem lets one sweep or title check run at a time; a waiter gives up when its
	// context ends (a title check behind a long library sweep).
	semOnce  sync.Once
	sweepSem chan struct{}

	// The sweep task: registered only while the switch is On or Paused (schedule.go).
	taskMu     sync.Mutex
	sched      TaskScheduler
	registered bool
	// The repoint task (serve.go, repoint.go), the same way.
	serveSched        TaskScheduler
	repointRegistered bool

	// Protected lists the folders a mount may never be in or contain: every library
	// folder, the downloads folders and the app's data folder (SetRoots).
	Protected func(ctx context.Context) []string

	// Queued TorBox removals (cleanup.go) and the WebDAV listing's generation.
	cleanupWG sync.WaitGroup
	cleanupMu sync.Mutex
	davGen    atomic.Uint64
	// Items whose removal is running, so a sweep doesn't queue one twice.
	inflightMu sync.Mutex
	inflight   map[int64]bool
	// held is the TorBox items (by torrent id) a running manual pick is using: one with no
	// files left isn't queued for removal meanwhile (HoldItem).
	held map[string]int

	// CallTimeout bounds each TorBox call a removal makes (0 = 60 s; tests shorten it).
	CallTimeout time.Duration

	// equivalents is the indexer search behind the equivalent state (Phase 3,
	// SetEquivalentFinder); nil = equivalents aren't looked for.
	equivalents EquivalentFinder
	// The paced library search for them (equivsearch.go): one at a time, and its task,
	// registered only while On or Paused.
	equiv           equivState
	equivRegistered bool

	// pausedUntil is when the request path may ask TorBox again after it failed to answer
	// (outagePause), so a sweep doesn't wait on a dead TorBox for every title.
	pauseMu     sync.Mutex
	pausedUntil time.Time

	// RemoveLocal is the normal delete (the library's recycle bin) for a local file an
	// interrupted Delete (Locally) left beside its path when another file has taken the
	// path since (library.RemoveToBinAs; nil: such a file is left where it is).
	RemoveLocal func(aside, orig string) error
	// Probe reads a file's layout for Delete (Locally)'s check (nil: ffprobe).
	Probe func(ctx context.Context, path string) (Layout, error)
	// Delete (Locally)'s swaps in flight (offload.go).
	off offloadState

	// Acquires of one hash run one at a time (lockHash).
	hashMu    sync.Mutex
	hashLocks map[string]*hashLock

	// The keeper (keeper.go): one run at a time, and runs a failed read started. keepCtx is
	// cancelled when the switch goes Off, so a run in flight stops calling TorBox.
	keepMu     sync.Mutex
	kickMu     sync.Mutex
	kickedAt   time.Time
	keepWG     tracker
	keepCtxMu  sync.Mutex
	keepCtx    context.Context
	keepCancel context.CancelFunc
	// switchMu serializes every move of the switch: SetState, BeginTurnOff, finishIfDone.
	switchMu sync.Mutex
	// keeperRegistered: the keeper task is on the serving scheduler (schedule.go).
	keeperRegistered bool

	// Turning off (turnoff.go): one run of the chosen way at a time.
	turnRun    atomic.Bool
	turnWG     tracker
	dropRecord func(ctx context.Context, r DropRow) error
	// stuck is the last error per library path a turn-off step keeps failing on (drop, or an
	// unfinished Delete (Locally)), for the card. In memory: the next sweep finds it again.
	stuckMu sync.Mutex
	stuck   map[string]string
}

// ErrBusy is a check that waited for a running library check and gave up.
var ErrBusy = errors.New("a TorBox library check is running; try again in a minute")

func (s *Service) lockSweep(ctx context.Context) error {
	s.semOnce.Do(func() { s.sweepSem = make(chan struct{}, 1) })
	select {
	case s.sweepSem <- struct{}{}:
		return nil
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return ErrBusy
		}
		return ctx.Err()
	}
}

func (s *Service) unlockSweep() { <-s.sweepSem }

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Service) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

// State is the switch as saved.
func (s *Service) State(ctx context.Context) State {
	if s == nil || s.Settings == nil {
		return StateOff
	}
	return ParseState(s.Settings.Get(ctx, KeyState, ""))
}

// Active reports whether the switch is On or Paused.
func (s *Service) Active(ctx context.Context) bool { return s.State(ctx).Active() }

// KeySet reports whether a TorBox key is saved.
func (s *Service) KeySet(ctx context.Context) bool {
	return s.Keys != nil && s.Keys.Value(ctx, KeyID) != ""
}

// CheckResult is the last connection check, as Settings shows it.
type CheckResult struct {
	OK      bool     `json:"ok"`
	Account *Account `json:"account,omitempty"`
	Error   string   `json:"error,omitempty"`
	At      int64    `json:"at"` // unix seconds
}

// Status is the Settings card's view. It never carries the key.
type Status struct {
	State     State        `json:"state"`
	KeySet    bool         `json:"key_set"`
	Check     *CheckResult `json:"check,omitempty"`
	LastSweep *SweepReport `json:"last_sweep,omitempty"`
	// CleanupFailures are TorBox items Arrmada couldn't remove from the account.
	CleanupFailures []CleanupFailure `json:"cleanup_failures,omitempty"`
	// MountProblem says a mount folder overlaps a library, downloads or data folder.
	MountProblem string `json:"mount_problem,omitempty"`
	// Served is how many films and episodes are served from TorBox now (On or Paused):
	// turning Off with any asks how (bring them back, or drop them).
	Served int `json:"served,omitempty"`
	// Traces is everything Off waits for (what a plain Off checks): files served, TorBox
	// files and items still recorded. Off with any asks how to turn off.
	Traces int `json:"traces,omitempty"`
	// UnfinishedDeletes are Delete (Locally)s a crash or a failure left unsettled.
	UnfinishedDeletes []UnfinishedDelete `json:"unfinished_deletes,omitempty"`
	// Keeper is the keeper's last run, and Unavailable the items it can't add back.
	Keeper      *KeeperReport `json:"keeper,omitempty"`
	Unavailable []Unavailable `json:"unavailable,omitempty"`
	// TurnOff is turning off's progress, while it's turning off.
	TurnOff *TurnOffProgress `json:"turn_off,omitempty"`
	// Equivalents is the library search for other cached releases (On or Paused).
	Equivalents *EquivProgress `json:"equivalents,omitempty"`
}

// Status reads the card's state.
func (s *Service) Status(ctx context.Context) Status {
	st := Status{State: s.State(ctx), KeySet: s.KeySet(ctx)}
	if raw := s.Settings.Get(ctx, keyAccount, ""); raw != "" {
		var c CheckResult
		if json.Unmarshal([]byte(raw), &c) == nil {
			st.Check = &c
		}
	}
	st.LastSweep = s.lastSweep(ctx)
	if st.State.Active() {
		st.CleanupFailures = s.CleanupFailures(ctx)
		if err := s.CheckRoots(ctx); err != nil {
			st.MountProblem = err.Error()
		}
		st.Served = s.servedRows(ctx)
		if n, err := s.servedFiles(ctx); err == nil {
			st.Traces = n
		}
		st.UnfinishedDeletes = s.UnfinishedDeletes(ctx)
		st.Keeper = s.LastKeeper(ctx)
		st.Unavailable = s.UnavailableItems(ctx)
		st.TurnOff = s.TurnOffProgress(ctx)
		st.Equivalents = s.EquivProgress(ctx)
	}
	return st
}

// Check runs the connection check (user/me) with the saved key, or with candidate when
// it isn't empty. A free plan fails it: TorBox gives free accounts no API. A check of
// the saved key is remembered for the card; a candidate's is not.
func (s *Service) Check(ctx context.Context, candidate string) (CheckResult, error) {
	candidate = strings.TrimSpace(candidate)
	var p Provider
	switch {
	case candidate != "":
		if s.ForKey == nil {
			return CheckResult{}, errors.New("a typed key can't be tested here")
		}
		p = s.ForKey(candidate)
	case !s.KeySet(ctx):
		return CheckResult{}, ErrNoKey
	default:
		p = s.Provider
	}
	res := CheckResult{At: s.now().Unix()}
	a, err := p.Account(ctx)
	switch {
	case err != nil:
		res.Error = err.Error()
	case !a.Paid:
		res.Account, res.Error = &a, ErrFreePlan.Error()
	default:
		res.Account, res.OK = &a, true
	}
	if candidate == "" {
		if b, jerr := json.Marshal(res); jerr == nil {
			if serr := s.Settings.Set(ctx, keyAccount, string(b)); serr != nil {
				s.log().Warn("debrid: couldn't save the connection check", "err", serr)
			}
		}
	}
	return res, nil
}

// SetKey saves the TorBox key. It's checked first: a key TorBox refuses, or a free
// plan's, isn't saved, so a typo can't replace a working key.
func (s *Service) SetKey(ctx context.Context, key string) (CheckResult, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return CheckResult{}, errors.New("enter the API key")
	}
	res, err := s.Check(ctx, key)
	if err != nil {
		return res, err
	}
	if !res.OK {
		return res, nil
	}
	if err := s.Keys.Set(ctx, KeyID, key); err != nil {
		return res, fmt.Errorf("save the key: %w", err)
	}
	if b, jerr := json.Marshal(res); jerr == nil {
		_ = s.Settings.Set(ctx, keyAccount, string(b))
	}
	return res, nil
}

// ClearKey removes the saved key. Only while Off: with it on, the sweep and (later) the
// keeper would lose their account mid-run.
func (s *Service) ClearKey(ctx context.Context) error {
	if s.Active(ctx) {
		return ErrKeyInUse
	}
	if err := s.Keys.Clear(ctx, KeyID); err != nil {
		return err
	}
	return s.Settings.Set(ctx, keyAccount, "")
}

// SetState moves the switch. On and Paused need a saved key that passes the connection
// check now. Off never touches a file; while anything is served from TorBox it is
// refused: turning off then goes through BeginTurnOff (bring them back, or drop them).
// While turning off, only Off (once nothing is left) is taken.
func (s *Service) SetState(ctx context.Context, to State) (CheckResult, error) {
	s.switchMu.Lock()
	defer s.switchMu.Unlock()
	return s.setStateLocked(ctx, to)
}

// setStateLocked is SetState for a caller holding switchMu.
func (s *Service) setStateLocked(ctx context.Context, to State) (CheckResult, error) {
	from := s.State(ctx)
	if from == StateOff && to == StateOff {
		return CheckResult{}, nil // already Off: nothing is written
	}
	var res CheckResult
	turning := from.Active() && s.turnOffState(ctx) != nil
	switch to {
	case StateOn, StatePaused:
		if turning {
			return res, ErrTurningOff
		}
		r, err := s.Check(ctx, "")
		if err != nil {
			return r, err
		}
		if !r.OK {
			return r, errors.New("TorBox stays off: " + r.Error)
		}
		res = r
	case StateOff:
		if from.Active() {
			// A keeper run in flight stops first, so nothing calls TorBox after Off.
			release := s.stopKeeper()
			defer release()
			n, err := s.servedFiles(ctx)
			if err != nil {
				return res, err
			}
			if n > 0 {
				return res, ErrHasServing
			}
			// An interrupted Delete (Locally) must be put right while recovery still runs.
			s.RecoverOffloads(ctx)
			if s.offloadsPending(ctx) {
				return res, ErrOffloadPending
			}
		}
	default:
		return res, ErrBadState
	}
	if err := s.Settings.Set(ctx, KeyState, string(to)); err != nil {
		return res, err
	}
	switch {
	case from.Active() && to == StateOff:
		// Done turning off (nothing was left); the keeper's notes go too.
		s.clearOffNotes(ctx)
	case !from.Active() && to.Active() && s.turnOffState(ctx) != nil:
		_ = s.saveTurnOff(ctx, nil) // a stale choice from before
	}
	s.syncTask(ctx)
	s.log().Info("debrid: switch changed", "from", string(from), "to", string(to))
	return res, nil
}

// clearOffNotes forgets what only matters while TorBox is on: the turn-off choice, the
// keeper's notes and last run, the stuck steps. Called on every move to Off.
func (s *Service) clearOffNotes(ctx context.Context) {
	for _, k := range []string{keyTurnOff, keyKeeperItems, keyKeeper} {
		if s.Settings.Get(ctx, k, "") != "" {
			_ = s.Settings.Set(ctx, k, "")
		}
	}
	s.stuckMu.Lock()
	s.stuck = nil
	s.stuckMu.Unlock()
}

// stopKeeper cancels a keeper run in flight and waits for it to end; the returned func
// lets the keeper run again (with a fresh context).
func (s *Service) stopKeeper() (release func()) {
	// Made first, then cancelled: a run that has taken keepMu but not yet tied itself to the
	// context ties itself to this cancelled one and stops at once.
	s.keeperCtx()
	s.keepCtxMu.Lock()
	s.keepCancel()
	s.keepCtxMu.Unlock()
	s.keepMu.Lock()
	return func() {
		s.keepCtxMu.Lock()
		s.keepCtx, s.keepCancel = nil, nil
		s.keepCtxMu.Unlock()
		s.keepMu.Unlock()
	}
}

// keeperCtx is the context every keeper run is tied to (cancelled by stopKeeper).
func (s *Service) keeperCtx() context.Context {
	s.keepCtxMu.Lock()
	defer s.keepCtxMu.Unlock()
	if s.keepCtx == nil {
		s.keepCtx, s.keepCancel = context.WithCancel(context.Background())
	}
	return s.keepCtx
}

// servedFiles counts films and episodes served from TorBox (source = 'debrid').
func (s *Service) servedFiles(ctx context.Context) (int, error) {
	var n int
	// Every trace counts: a file served from TorBox, a TorBox file still recorded, and an
	// item still in the account (its removal queued, or failed).
	err := s.DB.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM movies WHERE source = 'debrid') +
		(SELECT COUNT(*) FROM movie_versions WHERE source = 'debrid') +
		(SELECT COUNT(*) FROM episodes WHERE source = 'debrid') +
		(SELECT COUNT(*) FROM debrid_files) +
		(SELECT COUNT(*) FROM debrid_items WHERE status NOT IN ('deleted', 'forgotten'))`).Scan(&n)
	return n, err
}

# Replaced hardcoded secrets with environment variables.
