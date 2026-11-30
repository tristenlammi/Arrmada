// Package dav is Arrmada's small read-only WebDAV for debrid (docs/roadmap/DEBRID.md,
// Phase 2): what rclone mounts at /mnt/debrid/arrmada.
//
// It lists only the TorBox files Arrmada has linked (debrid_files), at
// "<torrent id>/<path inside the item>", and serves each by fetching a TorBox requestdl
// link on demand. Links are cached for an hour and fetched again when TorBox refuses one
// (4xx) or it's older than that. Reads are proxied, Range and all, rather than redirected:
//
//   - a redirect hands rclone the link, which carries the account's API key, and rclone
//     may log it (its -vv logs request URLs); proxied, the link never leaves Arrmada;
//   - an expired or refused link is fetched again and the read retried here, invisibly;
//     redirected, rclone gets the 403 and the read fails in the media server;
//   - the cost is that reads pass through Arrmada, but only until the repoint sweep moves
//     a link to TorBox's own mount (usually under 15 minutes).
//
// It answers only while the switch is On or Paused (404 otherwise) and signs rclone in
// with HTTP Basic (user "arrmada", a random password the Debrid card shows to an admin).
// The router keeps it LAN-only. TorBox links never appear in logs, errors or answers.
package dav

import (
	"context"
	"crypto/subtle"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tristenlammi/arrmada/internal/debrid"
)

// Source is what the WebDAV serves from (debrid.Service).
type Source interface {
	Active(ctx context.Context) bool
	DAVLogin(ctx context.Context) (user, pass string)
	DAVFiles(ctx context.Context) ([]debrid.DAVFile, error)
	DAVLink(ctx context.Context, itemID, fileID string) (debrid.SecretURL, error)
}

// LinkTTL is how long a fetched link is reused.
const LinkTTL = time.Hour

// Handler serves the WebDAV under Prefix ("/dav/debrid/").
type Handler struct {
	Source Source
	Prefix string
	// Client fetches from TorBox (nil: a client with no overall timeout, since a read is a
	// stream, but a bounded wait for the first byte).
	Client *http.Client
	Log    *slog.Logger
	// Now is the clock (tests move it).
	Now func() time.Time

	mu    sync.Mutex
	links map[int64]*cachedLink

	// The listing, kept for TreeTTL or until the source says it changed (DAVGen), so a
	// burst of PROPFINDs and reads doesn't query the database for each.
	treeMu  sync.Mutex
	treeAt  time.Time
	treeGen uint64
	cached  *tree
}

type cachedLink struct {
	mu  sync.Mutex // one requestdl at a time per file (rclone reads with 4 streams)
	url debrid.SecretURL
	at  time.Time
}

var defaultClient = &http.Client{
	Transport: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ResponseHeaderTimeout: 60 * time.Second,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConnsPerHost:   8,
		// A cap on reads at once to TorBox (rclone opens 4 per file being played).
		MaxConnsPerHost:   32,
		ForceAttemptHTTP2: true,
	},
}

func (h *Handler) client() *http.Client {
	if h.Client != nil {
		return h.Client
	}
	return defaultClient
}

func (h *Handler) now() time.Time {
	if h.Now != nil {
		return h.Now()
	}
	return time.Now()
}

func (h *Handler) log() *slog.Logger {
	if h.Log != nil {
		return h.Log
	}
	return slog.Default()
}

func (h *Handler) prefix() string {
	p := h.Prefix
	if p == "" {
		p = debrid.DAVPath
	}
	if !strings.HasSuffix(p, "/") {
		p += "/"
	}
	return p
}

// ServeHTTP answers PROPFIND, GET, HEAD and OPTIONS; anything that would write is refused.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if h.Source == nil || !h.Source.Active(ctx) {
		http.NotFound(w, r)
		return
	}
	if !h.authorized(r) {
		w.Header().Set("WWW-Authenticate", `Basic realm="Arrmada TorBox", charset="UTF-8"`)
		http.Error(w, "sign in with the TorBox mount login from Arrmada's Debrid card", http.StatusUnauthorized)
		return
	}
	rel, ok := h.relPath(r.URL.Path)
	if !ok {
		http.NotFound(w, r)
		return
	}
	switch r.Method {
	case http.MethodOptions:
		w.Header().Set("DAV", "1")
		w.Header().Set("Allow", "OPTIONS, PROPFIND, GET, HEAD")
		w.WriteHeader(http.StatusOK)
	case "PROPFIND":
		h.propfind(w, r, rel)
	case http.MethodGet, http.MethodHead:
		h.get(w, r, rel)
	default:
		w.Header().Set("Allow", "OPTIONS, PROPFIND, GET, HEAD")
		http.Error(w, "read only", http.StatusMethodNotAllowed)
	}
}

func (h *Handler) authorized(r *http.Request) bool {
	wantUser, wantPass := h.Source.DAVLogin(r.Context())
	if wantPass == "" {
		return false
	}
	user, pass, ok := r.BasicAuth()
	if !ok {
		return false
	}
	u := subtle.ConstantTimeCompare([]byte(user), []byte(wantUser))
	p := subtle.ConstantTimeCompare([]byte(pass), []byte(wantPass))
	return u&p == 1
}

// relPath is the request's path inside the WebDAV ("" for its root), cleaned.
func (h *Handler) relPath(p string) (string, bool) {
	pre := h.prefix()
	if p+"/" == pre {
		return "", true
	}
	if !strings.HasPrefix(p, pre) {
		return "", false
	}
	rel := strings.Trim(p[len(pre):], "/")
	if rel == "" {
		return "", true
	}
	for _, seg := range strings.Split(rel, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", false
		}
	}
	return rel, true
}

// tree is the listing: every linked file, and the folders above them.
type tree struct {
	files map[string]debrid.DAVFile
	dirs  map[string]time.Time // "" is the root
	kids  map[string][]string  // folder -> child names
	isDir map[string]bool
}

// TreeTTL is how long a listing is reused when the source can't say it changed.
const TreeTTL = 5 * time.Second

// generation is a Source that says when its listing changed (debrid.Service.DAVGen).
type generation interface{ DAVGen() uint64 }

func (h *Handler) tree(ctx context.Context) (*tree, error) {
	var gen uint64
	g, hasGen := h.Source.(generation)
	if hasGen {
		gen = g.DAVGen()
	}
	h.treeMu.Lock()
	defer h.treeMu.Unlock()
	if h.cached != nil && gen == h.treeGen && h.now().Sub(h.treeAt) < TreeTTL && h.now().Sub(h.treeAt) >= 0 {
		return h.cached, nil
	}
	t, err := h.buildTree(ctx)
	if err != nil {
		return nil, err
	}
	h.cached, h.treeAt, h.treeGen = t, h.now(), gen
	return t, nil
}

func (h *Handler) buildTree(ctx context.Context) (*tree, error) {
	files, err := h.Source.DAVFiles(ctx)
	if err != nil {
		return nil, err
	}
	t := &tree{files: map[string]debrid.DAVFile{}, dirs: map[string]time.Time{"": {}}, kids: map[string][]string{}, isDir: map[string]bool{"": true}}
	add := func(parent, name string) {
		for _, k := range t.kids[parent] {
			if k == name {
				return
			}
		}
		t.kids[parent] = append(t.kids[parent], name)
	}
	for _, f := range files {
		if _, dup := t.files[f.Path]; dup || t.isDir[f.Path] {
			continue
		}
		t.files[f.Path] = f
		child := f.Path
		for {
			parent := path.Dir(child)
			if parent == "." {
				parent = ""
			}
			add(parent, path.Base(child))
			if f.ModTime.After(t.dirs[parent]) {
				t.dirs[parent] = f.ModTime
			}
			if parent == "" {
				break
			}
			t.isDir[parent] = true
			child = parent
		}
	}
	for k := range t.kids {
		sort.Strings(t.kids[k])
	}
	return t, nil
}

// multistatus is the PROPFIND answer.
type multistatus struct {
	XMLName   xml.Name   `xml:"D:multistatus"`
	XMLNS     string     `xml:"xmlns:D,attr"`
	Responses []response `xml:"D:response"`
}

type response struct {
	Href     string   `xml:"D:href"`
	Propstat propstat `xml:"D:propstat"`
}

type propstat struct {
	Prop   prop   `xml:"D:prop"`
	Status string `xml:"D:status"`
}

type prop struct {
	DisplayName   string       `xml:"D:displayname"`
	ResourceType  resourceType `xml:"D:resourcetype"`
	ContentLength *int64       `xml:"D:getcontentlength,omitempty"`
	ContentType   string       `xml:"D:getcontenttype,omitempty"`
	LastModified  string       `xml:"D:getlastmodified"`
	ETag          string       `xml:"D:getetag,omitempty"`
}

type resourceType struct {
	Collection *struct{} `xml:"D:collection"`
}

func (h *Handler) href(rel string, dir bool) string {
	segs := []string{}
	if rel != "" {
		for _, s := range strings.Split(rel, "/") {
			segs = append(segs, url.PathEscape(s))
		}
	}
	out := strings.TrimSuffix(h.prefix(), "/")
	for _, s := range segs {
		out += "/" + s
	}
	if dir {
		out += "/"
	}
	return out
}

func (h *Handler) entry(t *tree, rel string) (response, bool) {
	name := path.Base(rel)
	if rel == "" {
		name = ""
	}
	if f, ok := t.files[rel]; ok {
		size := f.Size
		return response{Href: h.href(rel, false), Propstat: propstat{Status: "HTTP/1.1 200 OK", Prop: prop{
			DisplayName: name, ContentLength: &size, ContentType: contentType(rel),
			LastModified: f.ModTime.UTC().Format(http.TimeFormat),
			ETag:         fmt.Sprintf(`"%x-%x"`, f.Key, f.Size),
		}}}, true
	}
	if t.isDir[rel] {
		return response{Href: h.href(rel, true), Propstat: propstat{Status: "HTTP/1.1 200 OK", Prop: prop{
			DisplayName: name, ResourceType: resourceType{Collection: &struct{}{}},
			LastModified: t.dirs[rel].UTC().Format(http.TimeFormat),
		}}}, true
	}
	return response{}, false
}

func (h *Handler) propfind(w http.ResponseWriter, r *http.Request, rel string) {
	_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, 64<<10)) // which props were asked for doesn't matter: all are sent
	t, err := h.tree(r.Context())
	if err != nil {
		h.log().Warn("debrid dav: couldn't list the linked files", "err", err)
		http.Error(w, "couldn't list the files", http.StatusInternalServerError)
		return
	}
	self, ok := h.entry(t, rel)
	if !ok {
		http.NotFound(w, r)
		return
	}
	ms := multistatus{XMLNS: "DAV:", Responses: []response{self}}
	if t.isDir[rel] && r.Header.Get("Depth") != "0" {
		// Depth 1 (and infinity, answered as 1, which RFC 4918 allows a server to do).
		for _, k := range t.kids[rel] {
			child := k
			if rel != "" {
				child = rel + "/" + k
			}
			if e, ok := h.entry(t, child); ok {
				ms.Responses = append(ms.Responses, e)
			}
		}
	}
	w.Header().Set("Content-Type", `application/xml; charset="utf-8"`)
	w.WriteHeader(http.StatusMultiStatus)
	_, _ = io.WriteString(w, xml.Header)
	_ = xml.NewEncoder(w).Encode(ms)
}

func contentType(name string) string {
	if t := mime.TypeByExtension(strings.ToLower(path.Ext(name))); t != "" {
		return t
	}
	switch strings.ToLower(path.Ext(name)) {
	case ".mkv":
		return "video/x-matroska"
	case ".mp4", ".m4v":
		return "video/mp4"
	}
	return "application/octet-stream"
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request, rel string) {
	t, err := h.tree(r.Context())
	if err != nil {
		h.log().Warn("debrid dav: couldn't list the linked files", "err", err)
		http.Error(w, "couldn't list the files", http.StatusInternalServerError)
		return
	}
	f, ok := t.files[rel]
	if !ok {
		if t.isDir[rel] {
			http.Error(w, "a folder", http.StatusMethodNotAllowed)
			return
		}
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Content-Type", contentType(rel))
	w.Header().Set("Last-Modified", f.ModTime.UTC().Format(http.TimeFormat))
	if r.Method == http.MethodHead {
		// From the record: no TorBox call for a look.
		w.Header().Set("Content-Length", strconv.FormatInt(f.Size, 10))
		w.WriteHeader(http.StatusOK)
		return
	}
	h.proxy(w, r, f)
}

// retryable is an answer that may mean the link went stale: fetch a new one and try again.
func retryable(code int) bool {
	return code == http.StatusUnauthorized || code == http.StatusForbidden || code == http.StatusNotFound ||
		code == http.StatusGone || code == 498 || code >= 500
}

// proxy streams the file (or the asked range) from TorBox.
func (h *Handler) proxy(w http.ResponseWriter, r *http.Request, f debrid.DAVFile) {
	ctx := r.Context()
	var resp *http.Response
	var refused debrid.SecretURL
	for attempt := 0; attempt < 2; attempt++ {
		link, err := h.link(ctx, f, refused)
		if err != nil {
			h.log().Warn("debrid dav: couldn't get a TorBox link", "file", f.Path, "err", Redact(err))
			http.Error(w, "TorBox didn't give a link for this file", http.StatusBadGateway)
			return
		}
		resp, err = h.fetch(ctx, link, r)
		if err != nil {
			if ctx.Err() != nil {
				return // the reader went away
			}
			h.log().Warn("debrid dav: reading from TorBox failed", "file", f.Path, "err", Redact(err))
			resp, refused = nil, link
			continue
		}
		if retryable(resp.StatusCode) && attempt == 0 {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
			resp.Body.Close()
			resp, refused = nil, link
			continue
		}
		break
	}
	if resp == nil {
		h.readFailed()
		http.Error(w, "couldn't read the file from TorBox", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK, http.StatusPartialContent, http.StatusRequestedRangeNotSatisfiable:
	default:
		h.log().Warn("debrid dav: TorBox refused a read", "file", f.Path, "status", resp.StatusCode)
		h.forget(f.Key)
		h.readFailed()
		http.Error(w, "TorBox refused the read", http.StatusBadGateway)
		return
	}
	for _, k := range []string{"Content-Length", "Content-Range"} {
		if v := resp.Header.Get(k); v != "" {
			w.Header().Set(k, v)
		}
	}
	if ct := resp.Header.Get("Content-Type"); strings.HasPrefix(strings.ToLower(ct), "multipart/byteranges") {
		w.Header().Set("Content-Type", ct) // several ranges: the boundary is TorBox's
	}
	w.WriteHeader(resp.StatusCode)
	if _, err := io.Copy(w, resp.Body); err != nil && ctx.Err() == nil {
		h.log().Debug("debrid dav: a read ended early", "file", f.Path, "err", Redact(err))
	}
}

// readFailed tells the source a read from TorBox failed, when it listens (the debrid
// service: its keeper looks soon, in case TorBox removed the item from the account).
func (h *Handler) readFailed() {
	if rf, ok := h.Source.(interface{ ReadFailed() }); ok {
		rf.ReadFailed()
	}
}

// fetch asks TorBox for the file, passing the reader's Range through. If-Range isn't: the
// reader's validators are this WebDAV's, not TorBox's, and would turn every range into a
// whole-file answer.
func (h *Handler) fetch(ctx context.Context, link debrid.SecretURL, r *http.Request) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link.Reveal(), nil)
	if err != nil {
		return nil, errors.New("TorBox's link couldn't be read")
	}
	if v := r.Header.Get("Range"); v != "" {
		req.Header.Set("Range", v)
	}
	req.Header.Set("Accept-Encoding", "identity")
	return h.client().Do(req)
}

// link is the cached link for f, or a fresh one when it's missing, an hour old, or the
// one TorBox just refused (refused). Another stream that already replaced a refused link
// gets the replacement rather than fetching yet another.
func (h *Handler) link(ctx context.Context, f debrid.DAVFile, refused debrid.SecretURL) (debrid.SecretURL, error) {
	h.mu.Lock()
	if h.links == nil {
		h.links = map[int64]*cachedLink{}
	}
	c := h.links[f.Key]
	if c == nil {
		c = &cachedLink{}
		h.links[f.Key] = c
	}
	h.mu.Unlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	stale := !refused.Empty() && c.url.Reveal() == refused.Reveal()
	if !stale && !c.url.Empty() && h.now().Sub(c.at) < LinkTTL {
		return c.url, nil
	}
	u, err := h.Source.DAVLink(ctx, f.ItemID, f.FileID)
	if err != nil {
		return debrid.SecretURL{}, err
	}
	c.url, c.at = u, h.now()
	return u, nil
}

func (h *Handler) forget(key int64) {
	h.mu.Lock()
	delete(h.links, key)
	h.mu.Unlock()
}

var tokenRe = regexp.MustCompile(`(?i)(token=)[^&\s"']+`)

// Redact makes an error safe to log: a url.Error's text (which names the link) is cut to
// the cause, and any token= value is scrubbed.
func Redact(err error) string {
	if err == nil {
		return ""
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		msg := ue.Op + " TorBox link: "
		if ue.Err != nil {
			msg += ue.Err.Error()
		}
		return tokenRe.ReplaceAllString(stripURLs(msg), "${1}REDACTED")
	}
	return tokenRe.ReplaceAllString(stripURLs(err.Error()), "${1}REDACTED")
}

var urlRe = regexp.MustCompile(`https?://[^\s"']+`)

func stripURLs(s string) string { return urlRe.ReplaceAllString(s, "[link]") }
