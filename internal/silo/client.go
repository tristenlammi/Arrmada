// Package silo is a thin client for the parts of Silo's own API (/api/v2, the contract
// Silo locks with 1.0) that its Jellyfin-compatible API can't answer for another program:
// what everyone is playing (a Jellyfin-style /Sessions lists only the caller's own plays)
// and which accounts are administrators (every Jellyfin-style user says it isn't one). The
// rest of a Silo connection (identity, libraries, items, partial scans, sign-in, Quick
// Connect, posters) goes through internal/jellyfin, which speaks Silo's Jellyfin-compatible
// API. ids.go translates between the two APIs' ids.
//
// Built from Silo's documentation and OpenAPI document (contracts/api/v2/openapi.json in
// Silo-Server/silo-server, December 2026), not yet checked against a running server.
//
// Auth: an API key ("sa_…", made in Silo under Settings → API keys by an administrator,
// unscoped) goes in Authorization: Bearer. An account key with no X-Profile-Id acts as the
// account, so it carries the account's administrator role; a profile key never does.
package silo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// The kinds of failure callers act on; every error from a call wraps one (errors.Is), or
// is ErrNotConfigured on its own.
var (
	ErrNotConfigured = errors.New("silo is not configured")
	ErrUnauthorized  = errors.New("silo rejected the API key")
	ErrForbidden     = errors.New("silo refused the request")
	ErrNotFound      = errors.New("silo has no such thing")
	ErrUnreachable   = errors.New("silo isn't reachable")
)

// Error is one failed call: the call (method and path, never the query or the key) and
// what went wrong.
type Error struct {
	Op     string
	Status int
	Kind   error
	Detail string
}

func (e *Error) Error() string {
	var b strings.Builder
	switch {
	case e.Kind == ErrUnreachable:
		b.WriteString(ErrUnreachable.Error())
	case e.Kind != nil:
		fmt.Fprintf(&b, "%s (HTTP %d)", e.Kind.Error(), e.Status)
	default:
		fmt.Fprintf(&b, "silo returned HTTP %d", e.Status)
	}
	if e.Op != "" {
		b.WriteString(" on " + e.Op)
	}
	if e.Detail != "" {
		b.WriteString(": " + e.Detail)
	}
	return b.String()
}

func (e *Error) Unwrap() error { return e.Kind }

// Client talks to one Silo server's own API. Safe for concurrent use.
type Client struct {
	base string
	key  string
	http *http.Client
}

// New builds a client for Silo at baseURL (the address its web app is on, e.g.
// http://silo:8090) with an administrator's API key. hc may be nil.
func New(baseURL, apiKey string, hc *http.Client) *Client {
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second, Transport: transport()}
	}
	return &Client{base: strings.TrimRight(strings.TrimSpace(baseURL), "/"), key: strings.TrimSpace(apiKey), http: hc}
}

func transport() http.RoundTripper {
	tr := &http.Transport{Proxy: http.ProxyFromEnvironment}
	if dt, ok := http.DefaultTransport.(*http.Transport); ok {
		tr = dt.Clone()
	}
	tr.DialContext = (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	tr.TLSHandshakeTimeout = 10 * time.Second
	tr.ResponseHeaderTimeout = 15 * time.Second
	return tr
}

// BaseURL is the address the client talks to.
func (c *Client) BaseURL() string { return c.base }

func (c *Client) get(ctx context.Context, path string, q url.Values, out any) error {
	if c.base == "" || c.key == "" {
		return ErrNotConfigured
	}
	op := "GET " + path
	u := c.base + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return &Error{Op: op, Kind: ErrNotConfigured, Detail: "the server address isn't a valid URL"}
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.key)
	resp, err := c.http.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		detail := err.Error()
		if errors.Is(err, context.DeadlineExceeded) {
			detail = "timed out"
		}
		return &Error{Op: op, Kind: ErrUnreachable, Detail: detail}
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		e := &Error{Op: op, Status: resp.StatusCode}
		switch resp.StatusCode {
		case http.StatusUnauthorized:
			e.Kind = ErrUnauthorized
		case http.StatusForbidden:
			e.Kind = ErrForbidden
		case http.StatusNotFound:
			e.Kind = ErrNotFound
		default:
			e.Detail = problemTitle(body)
		}
		return e
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(out); err != nil {
		return &Error{Op: op, Status: resp.StatusCode, Detail: "unexpected answer: " + err.Error()}
	}
	return nil
}

// problemTitle is a problem+json answer's title, else a short first line.
func problemTitle(body []byte) string {
	var p struct {
		Title  string `json:"title"`
		Detail string `json:"detail"`
	}
	s := strings.TrimSpace(string(body))
	if json.Unmarshal(body, &p) == nil && p.Title != "" {
		s = p.Title
	}
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = s[:i]
	}
	if len(s) > 160 {
		s = s[:160] + "…"
	}
	return s
}

// page is Silo's cursor state on a collection.
type page struct {
	HasMore    bool   `json:"has_more"`
	NextCursor string `json:"next_cursor"`
}

// collect pages through a collection (at most 50 pages).
func collect[T any](ctx context.Context, c *Client, path string, q url.Values) ([]T, error) {
	var out []T
	if q == nil {
		q = url.Values{}
	}
	for range 50 {
		var p struct {
			Items []T   `json:"items"`
			Page  *page `json:"page"`
		}
		if err := c.get(ctx, path, q, &p); err != nil {
			return nil, err
		}
		out = append(out, p.Items...)
		if p.Page == nil || !p.Page.HasMore || p.Page.NextCursor == "" {
			break
		}
		q.Set("cursor", p.Page.NextCursor)
	}
	return out, nil
}

// Session is one live play from GET /api/v2/admin/sessions, with the fields Arrmada reads.
// Numbers that Silo may not know are pointers (null on the wire).
type Session struct {
	SessionID    string `json:"session_id"`
	UserID       string `json:"user_id"` // the account
	Username     string `json:"username"`
	ProfileID    string `json:"profile_id"`
	ProfileName  string `json:"profile_name"`
	MediaItemID  string `json:"media_item_id"` // content id: the episode's for an episode
	MediaTitle   string `json:"media_title"`   // the episode's title for an episode
	MediaType    string `json:"media_type"`    // movie | episode | … ("" unknown)
	SeriesTitle  string `json:"series_title"`
	SeasonNumber int    `json:"season_number"`
	EpisodeNum   int    `json:"episode_number"`

	FileDuration    *float64 `json:"file_duration"` // seconds
	PositionSeconds float64  `json:"position_seconds"`
	IsPaused        bool     `json:"is_paused"`
	StartedAt       string   `json:"started_at"`

	ClientIP        string `json:"client_ip"`
	ClientName      string `json:"client_name"`
	ClientLabel     string `json:"client_label"`
	ClientVersion   string `json:"client_version"`
	DeviceID        string `json:"device_id"`
	DevicePlatform  string `json:"device_platform"`
	IsJellyfinApp   bool   `json:"is_jellyfin_client"`
	StreamLocation  string `json:"stream_location"` // local | remote
	PlayMethod      string `json:"play_method"`
	EffectiveMethod string `json:"effective_play_method"` // direct | remux | direct_stream | transcode
	VideoDecision   string `json:"video_decision"`
	AudioDecision   string `json:"audio_decision"`
	TranscodeAudio  bool   `json:"transcode_audio"`

	SourceContainer   string `json:"source_container"`
	SourceVideoCodec  string `json:"source_video_codec"`
	SourceVideoHeight int    `json:"source_video_height"`
	SourceAudioCodec  string `json:"source_audio_codec"`
	SourceBitrateKbps *int64 `json:"source_bitrate_kbps"`

	TargetVideoCodec  string `json:"target_video_codec"`
	TargetAudioCodec  string `json:"target_audio_codec"`
	TargetResolution  string `json:"target_resolution"`
	OutputContainer   string `json:"output_container"`
	StreamBitrateKbps *int64 `json:"stream_bitrate_kbps"`
	TranscodeHWAccel  string `json:"transcode_hw_accel"`
}

// Sessions lists what is playing on Silo right now, every account's (admin key).
func (c *Client) Sessions(ctx context.Context) ([]Session, error) {
	return collect[Session](ctx, c, "/api/v2/admin/sessions", url.Values{"limit": {"200"}})
}

// SessionCapabilities checks the key can read live sessions (an administrator's key): the
// connection test for Silo's own address.
func (c *Client) SessionCapabilities(ctx context.Context) error {
	var v map[string]any
	return c.get(ctx, "/api/v2/admin/sessions/capabilities", nil, &v)
}

// Account is one Silo account from GET /api/v2/admin/users.
type Account struct {
	ID       string `json:"id"`
	Username string `json:"username"`
	Role     string `json:"role"` // "admin" for an administrator
	Enabled  bool   `json:"enabled"`
	IsOwner  bool   `json:"is_owner"`
}

// Profile is one profile of an account.
type Profile struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	IsPrimary bool   `json:"is_primary"`
}

// Accounts lists Silo's accounts (admin key).
func (c *Client) Accounts(ctx context.Context) ([]Account, error) {
	return collect[Account](ctx, c, "/api/v2/admin/users", url.Values{"limit": {"200"}})
}

// Profiles lists one account's profiles (admin key).
func (c *Client) Profiles(ctx context.Context, accountID string) ([]Profile, error) {
	return collect[Profile](ctx, c, "/api/v2/admin/users/"+url.PathEscape(accountID)+"/profiles", nil)
}

// AdminUserIDs is the Jellyfin-compatible user id (PseudoUserID) of every profile of every
// administrator account: who, signing in through the Jellyfin-compatible API, is really a
// Silo administrator.
func (c *Client) AdminUserIDs(ctx context.Context) (map[string]bool, error) {
	accounts, err := c.Accounts(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, a := range accounts {
		if !strings.EqualFold(a.Role, "admin") && !a.IsOwner {
			continue
		}
		profiles, err := c.Profiles(ctx, a.ID)
		if err != nil {
			return nil, err
		}
		for _, p := range profiles {
			out[PseudoUserID(a.ID, p.ID)] = true
		}
	}
	return out, nil
}
