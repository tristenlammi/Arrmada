package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/tristenlammi/arrmada/internal/auth"
	"github.com/tristenlammi/arrmada/internal/netutil"
)

const sessionCookieName = "arrmada_session"

type ctxKey int

const userCtxKey ctxKey = iota

func withUser(r *http.Request, u *auth.User) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), userCtxKey, u))
}

func userFrom(r *http.Request) (*auth.User, bool) {
	u, ok := r.Context().Value(userCtxKey).(*auth.User)
	return u, ok
}

// keyUseCtxKey marks a request made with a personal API key (and which key, what scope).
const keyUseCtxKey = userCtxKey + 1

func withKeyUse(r *http.Request, k *auth.KeyUse) *http.Request {
	return r.WithContext(context.WithValue(withUser(r, k.User).Context(), keyUseCtxKey, k))
}

// keyUseFrom is the personal API key a request came with, if it came with one.
func keyUseFrom(r *http.Request) (*auth.KeyUse, bool) {
	k, ok := r.Context().Value(keyUseCtxKey).(*auth.KeyUse)
	return k, ok && k != nil
}

// authenticate resolves the current user from a personal API key or a session cookie and
// stashes it in the request context. Enforcement is the job of the router's per-route
// scope check (router.go). Authentication is always enforced: there is no "local
// development" bypass, so a LAN-reachable instance is never wide open.
//
// It answers by itself in one case only: a request that presents a personal API key
// ("arrk_…") that isn't valid gets 401 — or 429 once its address has had too many wrong
// keys, counted like wrong passwords — rather than quietly going on as nobody. A key in
// the address (?apikey=arrk_…) is refused outright: addresses end up in proxy logs and
// browser history. A presented key wins over a cookie, so a key's limits can't be
// widened by a browser session riding along.
func (a *api) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if keyInQuery(r) {
			a.writeError(w, http.StatusBadRequest, "send API keys in the X-Api-Key header (or Authorization: Bearer), never in the address")
			return
		}
		if key := apiKeyFromRequest(r); key != "" {
			use, ok := a.checkAPIKey(w, r, key)
			if !ok {
				return
			}
			next.ServeHTTP(w, withKeyUse(r, use))
			return
		}
		var user *auth.User
		if c, err := r.Cookie(sessionCookieName); err == nil && c.Value != "" {
			if u, exp, err := a.deps.Auth.ValidateSessionInfo(r.Context(), c.Value); err == nil {
				user = u
				a.maybeExtendSession(w, r, c.Value, exp)
			}
		}
		if user != nil {
			r = withUser(r, user)
		}
		next.ServeHTTP(w, r)
	})
}

// Wrong personal API keys are counted two ways, both apart from wrong passwords so a broken
// script can't lock its owner out of signing in:
//   - per address and key (apiKeyFails, on loginLimiter: 10 in 15 minutes), so one stale
//     key in a script only slows itself down — every other key behind the same address
//     (a shared NAT, the n8n host) keeps working;
//   - per address over every key (apiKeySpray, on keySprayLimiter: keySprayMax in 15
//     minutes), the ceiling for something trying key after key.
//
// Neither ever stops a key that validates: a key is 256 random bits, so guessing one isn't
// the risk the counts are for, and refusing a right key would only break its owner. The
// counts shape the answer to wrong ones (429 instead of 401).
const keySprayMax = 50 // under the limiter's maxFailsKept, which bounds one key's record

func apiKeyFails(ip, key string) string {
	sum := sha256.Sum256([]byte(key))
	return "apikey:" + ip + ":" + hex.EncodeToString(sum[:8])
}

func apiKeySpray(ip string) string { return "apikey-any:" + ip }

// checkAPIKey validates a presented key, answering 429 or 401 itself when it can't be
// used. A right key always passes; a right one doesn't clear any count either, so holding
// one key can't wipe out the record of wrong ones.
func (a *api) checkAPIKey(w http.ResponseWriter, r *http.Request, key string) (*auth.KeyUse, bool) {
	ip := netutil.ClientIP(r)
	use, err := a.deps.Auth.ValidateAPIKey(r.Context(), key, ip)
	if err == nil {
		return use, true
	}
	if !errors.Is(err, auth.ErrNotFound) {
		a.deps.Log.Error("auth: could not check an API key", "err", err)
		a.writeError(w, http.StatusInternalServerError, "could not check the API key")
		return nil, false
	}
	perKey, spray := apiKeyFails(ip, key), apiKeySpray(ip)
	for _, c := range []struct {
		l   *loginLimiter
		key string
	}{{a.loginLimiter, perKey}, {a.keySprayLimiter, spray}} {
		if c.l == nil {
			continue
		}
		if blocked, retry := c.l.blocked(c.key); blocked {
			a.tooManyAttempts(w, retry)
			return nil, false
		}
	}
	if a.loginLimiter != nil {
		a.loginLimiter.fail(perKey, "")
	}
	if a.keySprayLimiter != nil {
		a.keySprayLimiter.fail(spray, "")
	}
	a.writeError(w, http.StatusUnauthorized, "this API key isn't valid: it may have been revoked or have expired")
	return nil, false
}

// keyInQuery reports whether the address carries something shaped like a personal API
// key, under any parameter name.
func keyInQuery(r *http.Request) bool {
	if !strings.Contains(r.URL.RawQuery, auth.APIKeyPrefix) {
		return false
	}
	for _, vs := range r.URL.Query() {
		for _, v := range vs {
			if auth.LooksLikeAPIKey(strings.TrimSpace(v)) {
				return true
			}
		}
	}
	return false
}

// maybeExtendSession slides a session that's past half its life: the expiry moves to a
// full TTL from now and the cookie is re-sent with it. Sessions in active use never run
// out mid-use, and it costs at most one write per session every couple of weeks.
// Revocation is unchanged: a password change deletes the sessions, and a disabled user
// fails validation before getting here.
func (a *api) maybeExtendSession(w http.ResponseWriter, r *http.Request, token string, exp time.Time) {
	ttl := a.deps.Auth.SessionTTL()
	if exp.IsZero() || time.Until(exp) >= ttl/2 {
		return
	}
	// A WebSocket upgrade hijacks the connection and never sends these headers, so the
	// database would slide while the browser's cookie kept its old expiry. Leave it to the
	// next ordinary request.
	if r.Header.Get("Upgrade") != "" {
		return
	}
	newExp, err := a.deps.Auth.ExtendSession(r.Context(), token)
	if err != nil {
		return // the session still works until its old expiry; try again next request
	}
	a.setSessionCookie(w, r, token, newExp)
}

// apiKeyFromRequest is the personal API key a request presents in X-Api-Key or
// Authorization: Bearer, or "". Only a value shaped like one counts: the same headers carry
// other things (an audiobook app's bearer token, another service's key for a public route),
// which were never this check's to judge.
func apiKeyFromRequest(r *http.Request) string {
	if k := strings.TrimSpace(r.Header.Get("X-Api-Key")); auth.LooksLikeAPIKey(k) {
		return k
	}
	if scheme, cred, ok := strings.Cut(strings.TrimSpace(r.Header.Get("Authorization")), " "); ok && strings.EqualFold(scheme, "Bearer") {
		if k := strings.TrimSpace(cred); auth.LooksLikeAPIKey(k) {
			return k
		}
	}
	return ""
}

type credentials struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// handleSetup creates the first admin account (only allowed when no users exist)
// and logs them in.
func (a *api) handleSetup(w http.ResponseWriter, r *http.Request) {
	// First-run setup is available until an admin exists — not just until the first
	// user exists — so an instance that somehow has only a requester (e.g. auth was
	// toggled) can still bootstrap its admin instead of being locked out.
	n, err := a.deps.Auth.CountAdmins(r.Context())
	if err != nil {
		a.writeError(w, http.StatusInternalServerError, "could not check setup state")
		return
	}
	if n > 0 {
		a.writeError(w, http.StatusConflict, "setup already complete")
		return
	}
	// Throttle the unauthenticated setup endpoint too: it's open to the whole LAN (and,
	// with ARRMADA_ALLOW_REMOTE_SETUP, the internet) until the first admin exists.
	if !a.loginAllowed(w, r, "setup:"+netutil.ClientIP(r)) {
		return
	}

	var body credentials
	if !a.decodeJSON(w, r, &body) {
		return
	}

	u, err := a.deps.Auth.CreateUser(r.Context(), body.Username, body.Password, auth.RoleAdmin, true)
	if err != nil {
		a.writeAuthError(w, err)
		return
	}
	a.startSession(w, r, u, http.StatusCreated)
}

// handleLogin authenticates a user and starts a session.
func (a *api) handleLogin(w http.ResponseWriter, r *http.Request) {
	var body credentials
	if !a.decodeJSON(w, r, &body) {
		return
	}
	ip := netutil.ClientIP(r)
	name := strings.ToLower(strings.TrimSpace(body.Username))
	ipKey, userKey := "login:"+ip, "login-user:"+name
	l := a.loginLimiter
	// One check at a time per address and username: the limits below only hear of a wrong
	// password after bcrypt, so guesses sent all at once would otherwise all get past them.
	release, ok := a.turns.acquire(r.Context(), ipKey, userKey)
	if !ok {
		a.tooManyAttempts(w, time.Second)
		return
	}
	defer release()
	// Two limits, both counting wrong passwords only. Per address: 10 failures in 15
	// minutes. Per username: a back-off that grows after 5 failures in an hour, applied
	// only to sign-ins from outside the LAN, so a stranger guessing the owner's name on
	// the internet can never stop the owner signing in at home.
	if l != nil {
		if ok, retry := l.blocked(ipKey); ok {
			a.tooManyAttempts(w, retry)
			return
		}
		if a.classifyExternal(r) {
			if ok, retry := l.delayed(userKey); ok {
				a.tooManyAttempts(w, retry)
				return
			}
		}
	}
	u, err := a.deps.Auth.Authenticate(r.Context(), body.Username, body.Password)
	if err != nil {
		if l != nil && errors.Is(err, auth.ErrInvalidCredentials) {
			l.fail(ipKey, name)
			if n := l.fail(userKey, name); n >= loginAlertAt && n%loginAlertAt == 0 {
				a.loginFailuresAlert(name, n, ip)
			}
		}
		a.writeAuthError(w, err)
		return
	}
	if l != nil {
		// Only this username's failures leave the address's record: knowing one
		// account's password mustn't wipe out guesses made at the others.
		l.reset(userKey, "")
		l.reset(ipKey, name)
	}
	// A session, or first the two-factor code (twofactor.go).
	a.finishPasswordSignIn(w, r, u)
}

// loginAlertAt is how many wrong passwords for one username within an hour raise a
// security.login_failures event (again at each further multiple).
const loginAlertAt = 20

// loginFailuresAlert reports a username under sustained guessing: a Warn line and a
// security.login_failures bus event (staff-only on the websocket, like every topic
// that isn't a user's own). Never the password.
func (a *api) loginFailuresAlert(username string, count int, lastIP string) {
	if a.deps.Log != nil {
		a.deps.Log.Warn("many failed sign-ins for one username", "username", username, "failures_last_hour", count, "last_ip", lastIP)
	}
	if a.deps.Bus != nil {
		a.deps.Bus.Publish("security.login_failures", map[string]any{"username": username, "count": count, "last_ip": lastIP})
	}
}

// tooManyAttempts answers 429 with a Retry-After of retry, rounded up to a second.
func (a *api) tooManyAttempts(w http.ResponseWriter, retry time.Duration) {
	w.Header().Set("Retry-After", strconv.Itoa(int(retry.Seconds())+1))
	a.writeError(w, http.StatusTooManyRequests, "too many attempts — try again in a bit")
}

// loginAllowed checks every provided rate-limit key; the first that trips writes
// a 429 with a Retry-After and returns false. Wide-open when no limiter is set.
func (a *api) loginAllowed(w http.ResponseWriter, r *http.Request, keys ...string) bool {
	if a.loginLimiter == nil {
		return true
	}
	for _, k := range keys {
		if ok, retry := a.loginLimiter.allow(k); !ok {
			a.tooManyAttempts(w, retry)
			return false
		}
	}
	return true
}

// handleLogout revokes the current session and clears the cookie.
func (a *api) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookieName); err == nil && c.Value != "" {
		_ = a.deps.Auth.DeleteSession(r.Context(), c.Value)
	}
	a.clearSessionCookie(w, r)
	a.writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handleMe returns the currently authenticated user.
func (a *api) handleMe(w http.ResponseWriter, r *http.Request) {
	u, _ := userFrom(r)
	a.writeJSON(w, http.StatusOK, map[string]any{"user": u})
}

func (a *api) startSession(w http.ResponseWriter, r *http.Request, u *auth.User, code int) {
	// The browser and a coarse network go with the session, for its owner's device list.
	token, expires, err := a.deps.Auth.CreateSessionFrom(r.Context(), u.ID, auth.SessionClient{UserAgent: r.UserAgent(), IP: netutil.ClientIP(r)})
	if err != nil {
		a.writeError(w, http.StatusInternalServerError, "could not create session")
		return
	}
	a.setSessionCookie(w, r, token, expires)
	a.writeJSON(w, code, map[string]any{"user": u})
}

// setSessionCookie writes the session cookie, on sign-in and whenever the session slides.
func (a *api) setSessionCookie(w http.ResponseWriter, r *http.Request, token string, expires time.Time) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    token,
		Path:     "/",
		Expires:  expires,
		HttpOnly: true,
		Secure:   requestIsHTTPS(r),
		SameSite: http.SameSiteLaxMode,
	})
}

func (a *api) clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   requestIsHTTPS(r),
		SameSite: http.SameSiteLaxMode,
	})
}

// requestIsHTTPS reports whether the ORIGINAL client request used HTTPS. Direct
// TLS sets r.TLS; behind a TLS-terminating reverse proxy (the exposed
// deployment) the proxy speaks plaintext to Go, so r.TLS is nil and we must
// trust the X-Forwarded-Proto / Forwarded header the proxy stamps. Without this
// the session cookie dropped its Secure flag exactly where it matters most.
func requestIsHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	// Forwarding headers mean nothing from an internet peer: only a local reverse
	// proxy (cloudflared, nginx, Caddy, Traefik) on a loopback/private address may
	// stamp X-Forwarded-Proto / Forwarded for us. Otherwise a visitor on plain
	// HTTP could forge X-Forwarded-Proto: https and strip the session cookie's
	// Secure flag exactly where it matters most.
	if !netutil.FromLocalProxy(r) {
		return false
	}
	if pr := r.Header.Get("X-Forwarded-Proto"); pr != "" {
		return strings.EqualFold(strings.TrimSpace(strings.Split(pr, ",")[0]), "https")
	}
	if f := r.Header.Get("Forwarded"); strings.Contains(strings.ToLower(f), "proto=https") {
		return true
	}
	return false
}

// decodeJSON reads a small JSON body into dst, writing a 400 and returning false
// on failure.
func (a *api) decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	return a.decodeJSONLimit(w, r, dst, 1<<20)
}

// decodeJSONLimit is decodeJSON with a caller-chosen body cap, for the few bodies
// that legitimately carry a file. A body over the cap is reported as such — a
// season-pack .torrent that quietly failed as "invalid request body" was the
// original sin here.
func (a *api) decodeJSONLimit(w http.ResponseWriter, r *http.Request, dst any, limit int64) bool {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			a.writeError(w, http.StatusRequestEntityTooLarge,
				fmt.Sprintf("request body is too large (over %d MB)", limit>>20))
			return false
		}
		// Name the field when the body carries one the handler doesn't take, so the
		// next client/server mismatch can be diagnosed from the UI's error line. The
		// encoding/json message has no typed error, so match its fixed prefix.
		if field, ok := strings.CutPrefix(err.Error(), "json: unknown field "); ok {
			a.writeError(w, http.StatusBadRequest, "invalid request body: unknown field "+field)
			return false
		}
		a.writeError(w, http.StatusBadRequest, "invalid request body")
		return false
	}
	return true
}

// optionalBodyMax caps the small optional JSON bodies decodeOptionalBody reads: a
// profile, a few season numbers, a reason.
const optionalBodyMax = 64 << 10

// decodeOptionalBody reads a small JSON body that may be left out. One over the cap is
// answered 413 here and ok is false. Anything else that isn't JSON is only reported as
// malformed, since some callers refuse that and some carry on without the body.
func (a *api) decodeOptionalBody(w http.ResponseWriter, r *http.Request, dst any) (malformed, ok bool) {
	if r.Body == nil {
		return false, true
	}
	r.Body = http.MaxBytesReader(w, r.Body, optionalBodyMax)
	err := json.NewDecoder(r.Body).Decode(dst)
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		a.writeError(w, http.StatusRequestEntityTooLarge,
			fmt.Sprintf("request body is too large (over %d KB)", optionalBodyMax>>10))
		return false, false
	}
	return err != nil && !errors.Is(err, io.EOF), true
}

// writeAuthError maps auth sentinel errors to HTTP status codes.
func (a *api) writeAuthError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, auth.ErrInvalidCredentials):
		a.writeError(w, http.StatusUnauthorized, err.Error())
	case errors.Is(err, auth.ErrUserExists):
		a.writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, auth.ErrWeakPassword), errors.Is(err, auth.ErrUsernameRequired):
		a.writeError(w, http.StatusBadRequest, err.Error())
	default:
		a.deps.Log.Error("auth error", "err", err)
		a.writeError(w, http.StatusInternalServerError, "authentication failed")
	}
}
