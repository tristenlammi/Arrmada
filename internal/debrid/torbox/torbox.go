// Package torbox is the TorBox implementation of debrid.Provider.
//
// The API key is a secret: it never appears in a log line or an error this package
// returns (redact scrubs both the key and any token= query value), and the links
// requestdl answers with carry it too, so they come back as debrid.SecretURL.
//
// Every call goes through one limiter (at most five a second) and cache checks are sent
// fifty hashes at a time, TorBox's limit per call.
package torbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tristenlammi/arrmada/internal/debrid"
)

// DefaultBaseURL is TorBox's API.
const DefaultBaseURL = "https://api.torbox.app"

// BatchSize is the most hashes one checkcached call takes.
const BatchSize = 50

// MinInterval spaces calls so there are at most five a second.
const MinInterval = 200 * time.Millisecond

// maxBody bounds how much of an answer is read (a big account's list is the largest).
const maxBody = 64 << 20

// Client talks to the TorBox API with one key.
type Client struct {
	base string
	key  func() string
	http *http.Client

	// lim is shared by every client made from this one (WithKey), so a key typed into
	// the connection check counts against the same five calls a second.
	lim *limiter
}

// limiter spaces calls interval apart.
type limiter struct {
	mu   sync.Mutex
	next time.Time // the earliest the next call may start
	// interval is MinInterval; tests shorten it.
	interval time.Duration
}

// Option adjusts a Client.
type Option func(*Client)

// WithBaseURL points the client at another server (tests).
func WithBaseURL(u string) Option { return func(c *Client) { c.base = strings.TrimRight(u, "/") } }

// WithHTTPClient swaps the HTTP client.
func WithHTTPClient(h *http.Client) Option { return func(c *Client) { c.http = h } }

// WithInterval sets the spacing between calls (tests; never below what TorBox allows in production).
func WithInterval(d time.Duration) Option { return func(c *Client) { c.lim.interval = d } }

// New makes a client that reads its key from key on every call, so a key saved in
// Settings takes effect at once.
func New(key func() string, opts ...Option) *Client {
	c := &Client{base: DefaultBaseURL, key: key, http: &http.Client{Timeout: 60 * time.Second}, lim: &limiter{interval: MinInterval}}
	for _, o := range opts {
		o(c)
	}
	return c
}

// NewWithKey is New with a fixed key (a key typed into the connection check).
func NewWithKey(key string, opts ...Option) *Client {
	return New(func() string { return key }, opts...)
}

// WithKey is a client for another key (one typed, not yet saved) that shares this
// client's server and rate limiter.
func (c *Client) WithKey(key string) *Client {
	return &Client{base: c.base, key: func() string { return key }, http: c.http, lim: c.lim}
}

var _ debrid.Provider = (*Client)(nil)

// envelope is every TorBox answer's wrapper.
type envelope struct {
	Success bool            `json:"success"`
	Error   json.RawMessage `json:"error"`
	Detail  string          `json:"detail"`
	Data    json.RawMessage `json:"data"`
}

// APIError is TorBox refusing a call, or answering with an HTTP error.
type APIError struct {
	Status int    // HTTP status
	Code   string // TorBox's error code ("BAD_TOKEN"), when it gave one
	Detail string // its message, already redacted
}

func (e *APIError) Error() string {
	msg := "TorBox"
	if e.Status != 0 && e.Status != http.StatusOK {
		msg += fmt.Sprintf(" answered %d", e.Status)
	}
	if e.Code != "" {
		msg += " (" + e.Code + ")"
	}
	if e.Detail != "" {
		msg += ": " + e.Detail
	}
	return msg
}

// ErrUnauthorized is a key TorBox doesn't accept.
var ErrUnauthorized = errors.New("TorBox didn't accept the API key")

// wait holds a call until the limiter lets it go.
func (c *Client) wait(ctx context.Context) error {
	l := c.lim
	l.mu.Lock()
	now := time.Now()
	start := l.next
	if start.Before(now) {
		start = now
	}
	l.next = start.Add(l.interval)
	l.mu.Unlock()
	if d := time.Until(start); d > 0 {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
	return nil
}

// tokenRe matches a token in a query string, whatever the key.
var tokenRe = regexp.MustCompile(`(?i)(token=)[^&\s"']+`)

// redactString removes the key, and any token= value, from s.
func redactString(s, key string) string {
	if key != "" {
		s = strings.ReplaceAll(s, key, "REDACTED")
		if q := url.QueryEscape(key); q != key {
			s = strings.ReplaceAll(s, q, "REDACTED")
		}
	}
	return tokenRe.ReplaceAllString(s, "${1}REDACTED")
}

// redactedError is an error whose text has been scrubbed. Unwrap gives nothing back, so
// no layer under it (a url.Error carrying the request URL, an echo of the key) can be
// printed by walking the chain. errors.Is still matches what the original matched (a
// context cancel, ErrUnauthorized) and errors.As still finds the APIError, whose detail
// was redacted in place; it finds nothing else.
type redactedError struct {
	msg  string
	orig error
}

func (e *redactedError) Error() string { return e.msg }

// Is reports whether the original error matched target. It hands nothing back.
func (e *redactedError) Is(target error) bool { return errors.Is(e.orig, target) }

// Transient reports whether the failure says TorBox itself is unwell: no answer (a
// network error, a timeout), an answer that isn't TorBox's JSON, or a 5xx or 429. A
// refusal (any other 4xx, a TorBox error code, a key it doesn't take) and a caller's
// cancellation aren't.
func (e *redactedError) Transient() bool {
	if errors.Is(e.orig, context.Canceled) || errors.Is(e.orig, ErrUnauthorized) || errors.Is(e.orig, debrid.ErrNoKey) {
		return false
	}
	var api *APIError
	if errors.As(e.orig, &api) {
		return api.Status >= 500 || api.Status == http.StatusTooManyRequests
	}
	return true
}

// As finds only the (already redacted) APIError.
func (e *redactedError) As(target any) bool {
	if p, ok := target.(**APIError); ok {
		return errors.As(e.orig, p)
	}
	return false
}

// redact makes err safe to log or show: no key, no token.
func (c *Client) redact(err error, key string) error {
	if err == nil {
		return nil
	}
	var api *APIError
	if errors.As(err, &api) {
		api.Detail = redactString(api.Detail, key)
	}
	return &redactedError{msg: redactString(err.Error(), key), orig: err}
}

// do makes one call and decodes the envelope's data into out (nil to ignore it).
func (c *Client) do(ctx context.Context, method, path string, query url.Values, body io.Reader, contentType string, out any) error {
	key := strings.TrimSpace(c.key())
	if key == "" {
		return debrid.ErrNoKey
	}
	_, err := c.call(ctx, key, method, path, query, body, contentType, out)
	return c.redact(err, key)
}

// call makes one call and decodes the envelope's data into out, handing back the
// envelope's detail line. Its errors may still carry the key: callers redact them.
func (c *Client) call(ctx context.Context, key, method, path string, query url.Values, body io.Reader, contentType string, out any) (string, error) {
	if err := c.wait(ctx); err != nil {
		return "", err
	}
	u := c.base + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Accept", "application/json")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return "", fmt.Errorf("read TorBox's answer: %w", err)
	}
	var env envelope
	jerr := json.Unmarshal(raw, &env)
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		if jerr == nil && (env.Detail != "" || len(env.Error) > 0) {
			return "", fmt.Errorf("%w: %w", ErrUnauthorized, apiErr(resp.StatusCode, env))
		}
		return "", ErrUnauthorized
	}
	if jerr != nil {
		if resp.StatusCode >= 300 {
			return "", &APIError{Status: resp.StatusCode}
		}
		return "", fmt.Errorf("TorBox's answer wasn't JSON: %w", jerr)
	}
	if resp.StatusCode >= 300 || !env.Success {
		e := apiErr(resp.StatusCode, env)
		if e.Code == "BAD_TOKEN" || e.Code == "AUTH_ERROR" || e.Code == "NO_AUTH" {
			return "", fmt.Errorf("%w: %w", ErrUnauthorized, e)
		}
		return "", e
	}
	if out == nil || len(env.Data) == 0 || string(env.Data) == "null" {
		return env.Detail, nil
	}
	if err := json.Unmarshal(env.Data, out); err != nil {
		return "", fmt.Errorf("TorBox's answer had an unexpected shape: %w", err)
	}
	return env.Detail, nil
}

func apiErr(status int, env envelope) *APIError {
	e := &APIError{Status: status, Detail: env.Detail}
	var code string
	if json.Unmarshal(env.Error, &code) == nil {
		e.Code = code
	}
	return e
}

// userMe is the part of user/me Arrmada reads. Everything else it returns (email, ids,
// settings) is ignored and never stored.
type userMe struct {
	Plan             int    `json:"plan"`
	AdditionalSlots  int    `json:"additional_concurrent_slots"`
	PremiumExpiresAt string `json:"premium_expires_at"`
	IsSubscribed     bool   `json:"is_subscribed"`
	// CooldownUntil is when the account may add again (a timestamp, or null). Read as raw
	// JSON: its exact type isn't documented.
	CooldownUntil json.RawMessage `json:"cooldown_until"`
}

// plans is TorBox's plan numbers: name, included download slots, permanent storage
// (AirLock). From TorBox's pricing (2026-11); a plan number Arrmada doesn't know reads
// as paid with unknown limits.
var plans = map[int]struct {
	name      string
	slots     int
	permanent int64
	// maxDownload is the biggest single download the plan takes.
	maxDownload int64
}{
	0: {"Free", 1, 0, 0},
	1: {"Essential", 3, 300 << 30, 200 << 30},
	2: {"Pro", 10, 1 << 40, 1 << 40},
	3: {"Standard", 5, 500 << 30, 200 << 30},
}

// Account is GET /v1/api/user/me.
func (c *Client) Account(ctx context.Context) (debrid.Account, error) {
	var me userMe
	if err := c.do(ctx, http.MethodGet, "/v1/api/user/me", nil, nil, "", &me); err != nil {
		return debrid.Account{}, err
	}
	return accountFrom(me), nil
}

func accountFrom(me userMe) debrid.Account {
	a := debrid.Account{Plan: me.Plan, Paid: me.Plan != 0, ExpiresAt: me.PremiumExpiresAt}
	if p, ok := plans[me.Plan]; ok {
		a.PlanName, a.Slots, a.PermanentBytes, a.MaxDownloadBytes = p.name, p.slots+me.AdditionalSlots, p.permanent, p.maxDownload
	} else {
		a.PlanName = "Plan " + strconv.Itoa(me.Plan)
		a.Slots = me.AdditionalSlots
	}
	a.CooldownUntil = cooldown(me.CooldownUntil)
	return a
}

// cooldown reads user/me's cooldown_until: a string timestamp, or a number of unix seconds.
// null, "" and anything else read as no cooldown.
func cooldown(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.TrimSpace(s)
	}
	var n json.Number
	if json.Unmarshal(raw, &n) == nil {
		if secs, err := n.Int64(); err == nil && secs > 0 {
			return time.Unix(secs, 0).UTC().Format(time.RFC3339)
		}
	}
	return ""
}

// cachedEntry is one checkcached answer in list format.
type cachedEntry struct {
	Name  string `json:"name"`
	Size  int64  `json:"size"`
	Hash  string `json:"hash"`
	Files []struct {
		Name string `json:"name"`
		Size int64  `json:"size"`
	} `json:"files"`
}

// CheckCached is GET /v1/api/torrents/checkcached, fifty hashes a call, asking for the
// file lists so a caller can match a local file by size.
func (c *Client) CheckCached(ctx context.Context, hashes []string) (map[string]debrid.Cached, error) {
	out := map[string]debrid.Cached{}
	clean := normalizeHashes(hashes)
	for start := 0; start < len(clean); start += BatchSize {
		end := min(start+BatchSize, len(clean))
		q := url.Values{}
		q.Set("hash", strings.Join(clean[start:end], ","))
		q.Set("format", "list")
		q.Set("list_files", "true")
		var entries []cachedEntry
		if err := c.do(ctx, http.MethodGet, "/v1/api/torrents/checkcached", q, nil, "", &entries); err != nil {
			return nil, err
		}
		for _, e := range entries {
			h := strings.ToLower(strings.TrimSpace(e.Hash))
			if h == "" {
				continue
			}
			cd := debrid.Cached{Hash: h, Name: e.Name, Size: e.Size}
			for _, f := range e.Files {
				cd.Files = append(cd.Files, debrid.CachedFile{Name: f.Name, Size: f.Size})
			}
			out[h] = cd
		}
	}
	return out, nil
}

// normalizeHashes lower-cases, trims and de-duplicates, keeping the first order.
func normalizeHashes(hashes []string) []string {
	seen := make(map[string]bool, len(hashes))
	out := make([]string, 0, len(hashes))
	for _, h := range hashes {
		h = strings.ToLower(strings.TrimSpace(h))
		if h == "" || seen[h] {
			continue
		}
		seen[h] = true
		out = append(out, h)
	}
	return out
}

// Add is POST /v1/api/torrents/createtorrent with the magnet, seeding off (seed=3) and
// no zip.
func (c *Client) Add(ctx context.Context, magnet string) (debrid.Added, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for _, kv := range [][2]string{{"magnet", magnet}, {"seed", "3"}, {"allow_zip", "false"}} {
		if err := mw.WriteField(kv[0], kv[1]); err != nil {
			return debrid.Added{}, err
		}
	}
	if err := mw.Close(); err != nil {
		return debrid.Added{}, err
	}
	var res struct {
		TorrentID json.Number `json:"torrent_id"`
		Hash      string      `json:"hash"`
	}
	// The detail ("Found Cached Torrent. Using Cached Download.") says whether it was
	// cached.
	key := strings.TrimSpace(c.key())
	if key == "" {
		return debrid.Added{}, debrid.ErrNoKey
	}
	detail, err := c.call(ctx, key, http.MethodPost, "/v1/api/torrents/createtorrent", nil, &buf, mw.FormDataContentType(), &res)
	if err != nil {
		return debrid.Added{}, c.redact(err, key)
	}
	return debrid.Added{ID: res.TorrentID.String(), Hash: strings.ToLower(res.Hash), Cached: strings.Contains(strings.ToLower(detail), "cached")}, nil
}

// mylistItem is one torrent in mylist.
type mylistItem struct {
	ID            json.Number `json:"id"`
	Hash          string      `json:"hash"`
	Name          string      `json:"name"`
	Size          int64       `json:"size"`
	DownloadState string      `json:"download_state"`
	Files         []struct {
		ID   json.Number `json:"id"`
		Name string      `json:"name"`
		Size int64       `json:"size"`
	} `json:"files"`
}

func (m mylistItem) item() debrid.Item {
	it := debrid.Item{ID: m.ID.String(), Hash: strings.ToLower(m.Hash), Name: m.Name, Size: m.Size, State: m.DownloadState}
	for _, f := range m.Files {
		it.Files = append(it.Files, debrid.File{ID: f.ID.String(), Name: f.Name, Size: f.Size})
	}
	return it
}

// ListPage is how many items one mylist call asks for (TorBox's default limit).
const ListPage = 1000

// maxListPages bounds a listing (a million items) so a server that keeps answering full
// pages can't loop it forever; hitting it is an error, never a partial list.
const maxListPages = 1000

// List is GET /v1/api/torrents/mylist?bypass_cache=true, page by page (offset, limit),
// until a page comes back short: every item in the account, fresh. Any failure is an
// error, never part of the list.
func (c *Client) List(ctx context.Context) ([]debrid.Item, error) {
	var out []debrid.Item
	for page := 0; page < maxListPages; page++ {
		q := url.Values{}
		q.Set("bypass_cache", "true")
		q.Set("offset", strconv.Itoa(page*ListPage))
		q.Set("limit", strconv.Itoa(ListPage))
		var items []mylistItem
		if err := c.do(ctx, http.MethodGet, "/v1/api/torrents/mylist", q, nil, "", &items); err != nil {
			var api *APIError
			if errors.As(err, &api) && api.Code == "ITEM_NOT_FOUND" {
				return out, nil // TorBox's "No torrents found for this user." past the end
			}
			return nil, err
		}
		for _, m := range items {
			out = append(out, m.item())
		}
		if len(items) < ListPage {
			return out, nil
		}
	}
	return nil, fmt.Errorf("TorBox's list didn't end after %d pages", maxListPages)
}

// Item is one item in the account, with its files (mylist with its id).
func (c *Client) Item(ctx context.Context, itemID string) (debrid.Item, error) {
	q := url.Values{}
	q.Set("bypass_cache", "true")
	q.Set("id", itemID)
	var m mylistItem
	if err := c.do(ctx, http.MethodGet, "/v1/api/torrents/mylist", q, nil, "", &m); err != nil {
		return debrid.Item{}, err
	}
	return m.item(), nil
}

// Files is one item's files (mylist with its id).
func (c *Client) Files(ctx context.Context, itemID string) ([]debrid.File, error) {
	q := url.Values{}
	q.Set("bypass_cache", "true")
	q.Set("id", itemID)
	var m mylistItem
	if err := c.do(ctx, http.MethodGet, "/v1/api/torrents/mylist", q, nil, "", &m); err != nil {
		return nil, err
	}
	return m.item().Files, nil
}

// Link is GET /v1/api/torrents/requestdl. TorBox takes the key as a query parameter
// here, and the link it answers with carries it too: both stay out of logs and errors.
func (c *Client) Link(ctx context.Context, itemID, fileID string) (debrid.SecretURL, error) {
	key := strings.TrimSpace(c.key())
	if key == "" {
		return debrid.SecretURL{}, debrid.ErrNoKey
	}
	q := url.Values{}
	q.Set("token", key)
	q.Set("torrent_id", itemID)
	q.Set("file_id", fileID)
	var link string
	if _, err := c.call(ctx, key, http.MethodGet, "/v1/api/torrents/requestdl", q, nil, "", &link); err != nil {
		return debrid.SecretURL{}, c.redact(err, key)
	}
	if link == "" {
		return debrid.SecretURL{}, errors.New("TorBox gave no link")
	}
	return debrid.NewSecretURL(link), nil
}

// Delete is POST /v1/api/torrents/controltorrent {operation: delete}. It removes the
// item from the TorBox account only.
func (c *Client) Delete(ctx context.Context, itemID string) error {
	id, err := strconv.ParseInt(itemID, 10, 64)
	if err != nil {
		return fmt.Errorf("not a TorBox torrent id: %q", itemID)
	}
	body, _ := json.Marshal(map[string]any{"torrent_id": id, "operation": "delete"})
	err = c.do(ctx, http.MethodPost, "/v1/api/torrents/controltorrent", nil, bytes.NewReader(body), "application/json", nil)
	if alreadyGone(err) {
		return nil // not in the account (any more): what a delete wants
	}
	return err
}

// alreadyGone reports TorBox saying, in its own JSON error envelope, that the torrent
// isn't in the account: ITEM_NOT_FOUND ("The item you queried cannot be found.") or
// NOT_OWNER ("The item does not exist, or does not belong to the user.", which for an id
// taken from this account's own list means it's gone). A transport-level answer (a 404
// page, a proxy error) carries no such code and is never taken for "gone". From TorBox's
// error table (api-docs.torbox.app/docs/errors); controltorrent's exact answer for an
// unknown id isn't documented or confirmed live (2026-11-30).
func alreadyGone(err error) bool {
	var api *APIError
	if err == nil || !errors.As(err, &api) {
		return false
	}
	switch api.Code {
	case "ITEM_NOT_FOUND", "NOT_OWNER":
		return true
	}
	return false
}
