// Package debrid is TorBox (debrid) as an optional second source for films and episodes
// (docs/roadmap/DEBRID.md).
//
// It is off by default. While the switch is Off nothing here calls TorBox, schedules a
// job, or reads or writes the debrid columns: every entry point checks the state first.
// Debrid never deletes or changes a local media file; this package only reads the
// library and writes its own columns (cache_state, cache_checked_at).
//
// The provider sits behind an interface so another one could be added later; TorBox
// (internal/debrid/torbox) is the only implementation.
package debrid

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
)

// Provider is one debrid service account.
type Provider interface {
	// Account is the account behind the key: its plan and limits.
	Account(ctx context.Context) (Account, error)
	// CheckCached says which of hashes the provider has cached, keyed by lower-case hash.
	// Hashes it hasn't cached are absent from the map.
	CheckCached(ctx context.Context, hashes []string) (map[string]Cached, error)
	// Add adds a torrent (by magnet) to the account.
	Add(ctx context.Context, magnet string) (Added, error)
	// List is every item in the account.
	List(ctx context.Context) ([]Item, error)
	// Files is one item's files.
	Files(ctx context.Context, itemID string) ([]File, error)
	// Link is a direct download link for one file. It carries the account's key.
	Link(ctx context.Context, itemID, fileID string) (SecretURL, error)
	// Delete removes an item from the account (never anything local).
	Delete(ctx context.Context, itemID string) error
}

// Account is what the connection check shows.
type Account struct {
	Plan     int    `json:"plan"`      // the provider's plan number (TorBox: 0 free, 1 Essential, 2 Pro, 3 Standard)
	PlanName string `json:"plan_name"` // "Standard"
	Paid     bool   `json:"paid"`
	// Slots is how many downloads may run at once (the plan's own plus any bought).
	Slots int `json:"slots"`
	// PermanentBytes is the plan's permanent storage (TorBox AirLock); 0 when unknown.
	PermanentBytes int64 `json:"permanent_bytes"`
	// ExpiresAt is when the paid plan runs out (RFC 3339 as the provider gave it), if it said.
	ExpiresAt string `json:"expires_at,omitempty"`
	// MaxDownloadBytes is the biggest single download the plan takes (TorBox: 200 GB on
	// Essential and Standard, 1 TB on Pro); 0 when unknown.
	MaxDownloadBytes int64 `json:"max_download_bytes,omitempty"`
	// CooldownUntil is when the account may add again, when the provider says it's cooling
	// down (TorBox's user/me cooldown_until, as given); "" for none.
	CooldownUntil string `json:"cooldown_until,omitempty"`
}

// Cached is one cached torrent as a cache check describes it.
type Cached struct {
	Hash  string       `json:"hash"`
	Name  string       `json:"name"`
	Size  int64        `json:"size"`
	Files []CachedFile `json:"files,omitempty"` // empty when the provider didn't list them
}

// CachedFile is one file inside a cached torrent.
type CachedFile struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
}

// Added is the result of adding a torrent.
type Added struct {
	ID     string `json:"id"`
	Hash   string `json:"hash"`
	Cached bool   `json:"cached"` // it was already cached, so it's ready now
}

// Item is one torrent in the account.
type Item struct {
	ID    string `json:"id"`
	Hash  string `json:"hash"`
	Name  string `json:"name"`
	Size  int64  `json:"size"`
	State string `json:"state"` // the provider's download state ("cached", "downloading", …)
	Files []File `json:"files,omitempty"`
}

// File is one file of an item in the account.
type File struct {
	ID   string `json:"id"`
	Name string `json:"name"` // its path inside the item, as the provider lists it
	Size int64  `json:"size"`
}

// SecretURL is a link that carries the account's key (TorBox's requestdl answer). It
// prints, logs and marshals as a placeholder; only Reveal gives the real link, for the
// one caller that fetches it.
type SecretURL struct{ u string }

// NewSecretURL wraps a link.
func NewSecretURL(u string) SecretURL { return SecretURL{u: u} }

// Reveal is the real link. Never log it or send it to a browser.
func (s SecretURL) Reveal() string { return s.u }

// Empty reports whether there's no link.
func (s SecretURL) Empty() bool { return s.u == "" }

const redactedLink = "[link redacted]"

func (s SecretURL) String() string               { return redactedLink }
func (s SecretURL) GoString() string             { return redactedLink }
func (s SecretURL) LogValue() slog.Value         { return slog.StringValue(redactedLink) }
func (s SecretURL) MarshalJSON() ([]byte, error) { return []byte(`"` + redactedLink + `"`), nil }
func (s SecretURL) MarshalText() ([]byte, error) { return []byte(redactedLink), nil }

// Format covers every fmt verb (%s, %q, %x, %#v…), so no verb prints the link.
func (s SecretURL) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte(redactedLink)) }

// State is the debrid switch.
type State string

// The switch's states. Off is the default and means "as if debrid didn't exist".
const (
	StateOff    State = "off"
	StateOn     State = "on"
	StatePaused State = "paused"
)

// KeyState is the setting that holds the switch ("off", "on" or "paused"; anything else,
// including no value, is Off).
const KeyState = "debrid.enabled"

// KeyID is the TorBox API key's id among the provider credentials (internal/apikeys).
const KeyID = "torbox"

// ParseState reads a stored or requested state; anything unknown is Off.
func ParseState(s string) State {
	switch State(strings.ToLower(strings.TrimSpace(s))) {
	case StateOn:
		return StateOn
	case StatePaused:
		return StatePaused
	}
	return StateOff
}

// Active reports whether debrid is in use at all (On or Paused): the indicator, the
// sweeps and (later) serving run only then.
func (s State) Active() bool { return s == StateOn || s == StatePaused }

// Errors the API layer turns into messages.
var (
	ErrOff            = errors.New("TorBox is switched off")
	ErrNoKey          = errors.New("no TorBox API key is saved")
	ErrFreePlan       = errors.New("this TorBox account is on the free plan, which has no API access; a paid plan is needed")
	ErrBadState       = errors.New("unknown state; use off, on or paused")
	ErrKeyInUse       = errors.New("switch TorBox off before removing its key")
	ErrOffloadPending = errors.New("an interrupted Delete (Locally) is still being put right; try again in a few minutes")
	ErrHasServing     = errors.New("some films or episodes are served from TorBox: choose whether to bring them back locally or drop them")
)
