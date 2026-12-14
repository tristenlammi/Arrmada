// Package notify sends the owner's alerts through Apprise (80+ services from a single URL
// scheme): grabs and imports, requests, Plex watch events, and whatever else the event
// catalog (catalog.go) declares. It's a CRUD store of connections — each an Apprise URL
// plus the events it subscribes to — and a dispatcher that fans each event out to the
// connections that want it. Apprise is bundled in the image; delivery shells out to the
// `apprise` CLI. An n8n / Webhook connection (webhook.go) is POSTed signed JSON instead.
package notify

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os/exec"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/tristenlammi/arrmada/internal/eventbus"
	"github.com/tristenlammi/arrmada/internal/store"
	"github.com/tristenlammi/arrmada/internal/toolrun"
)

// ErrNotFound is returned when a connection id doesn't exist.
var ErrNotFound = errors.New("notification connection not found")

// Connection is one configured notification target — an Apprise URL plus the catalog
// events it subscribes to.
type Connection struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	Kind string `json:"kind"` // free-form label / service hint (informational)
	// URL is an Apprise URL (discord://, tgram://, mailto://, ntfy://, …). It often holds a
	// token or password, so it never goes out in JSON: the API answers with URLHint.
	URL     string   `json:"-"`
	Events  []string `json:"events"` // catalog keys, sorted
	Enabled bool     `json:"enabled"`
	// Config holds what a non-Apprise kind needs: {"user_id": N} for KindWebPush.
	Config json.RawMessage `json:"config"`
	// Options are the admin's choices about the messages: whose Plex streams, remote
	// or transcodes only (filters.go). Never secret.
	Options Options `json:"options"`
}

// KindWebPush is a connection that delivers as Web Push to one user's subscribed
// browsers and phones ("This device") instead of through an Apprise URL.
const KindWebPush = "webpush"

// PushConfig is a KindWebPush connection's Config.
type PushConfig struct {
	UserID int64 `json:"user_id"`
}

// PushUserID is the user a KindWebPush connection delivers to (0 if none).
func (c Connection) PushUserID() int64 {
	var pc PushConfig
	if len(c.Config) > 0 {
		_ = json.Unmarshal(c.Config, &pc)
	}
	return pc.UserID
}

// PushConfigFor is the Config of a push connection for userID.
func PushConfigFor(userID int64) json.RawMessage {
	b, _ := json.Marshal(PushConfig{UserID: userID})
	return b
}

func configOrEmpty(c json.RawMessage) string {
	if len(c) == 0 {
		return "{}"
	}
	return string(c)
}

// Subscribes reports whether the connection wants an event.
func (c Connection) Subscribes(key string) bool {
	for _, e := range c.Events {
		if e == key {
			return true
		}
	}
	return false
}

// Service stores connections and delivers notifications to them via Apprise.
type Service struct {
	db      *sql.DB
	bus     *eventbus.Bus
	log     *slog.Logger
	apprise string // path to the apprise binary ("" if not found)
	// transport sends one message to one Apprise URL. It's the apprise CLI; tests swap
	// it for a recorder (SetTransport).
	transport Transport

	// pusher delivers KindWebPush connections; pushAllowed says whether the connection's
	// user may still receive admin alerts (still staff, not disabled). Both set by SetPusher.
	pusher      Pusher
	pushAllowed func(ctx context.Context, userID int64) bool

	// The delivery queue (queue.go): wake nudges the worker, now and poll are the clock
	// and the idle interval (tests shorten them).
	wake chan struct{}
	now  func() time.Time
	poll time.Duration

	// streams remembers recent Plex alerts per connection (filters.go).
	streams *streamMemory

	// hooks are the outside address and the poster sources (attach.go); tempDir is where
	// a fetched Plex poster waits for its send ("" = the system's temp folder).
	hooks   hooks
	tempDir string
	// attachTransport sends a message with a poster attached; nil (after SetTransport)
	// sends through transport without it.
	attachTransport AttachTransport
	// webhook sends n8n / Webhook connections' JSON (webhook.go).
	webhook *http.Client
}

// Transport sends one message to one Apprise URL. An error's text must not quote the
// URL (Send scrubs its own).
type Transport func(ctx context.Context, url, title, body string) error

// AttachTransport is Transport with an attachment: a poster URL or a local file.
type AttachTransport func(ctx context.Context, url, title, body, attach string) error

// NewService wires the notification service.
func NewService(db *sql.DB, bus *eventbus.Bus, log *slog.Logger) *Service {
	s := &Service{db: db, bus: bus, log: log, wake: make(chan struct{}, 1), now: time.Now, poll: defaultQueuePoll, streams: newStreamMemory(), webhook: newWebhookClient()}
	if p, err := exec.LookPath("apprise"); err == nil {
		s.apprise = p
	} else {
		log.Warn("notify: apprise binary not found — notifications will not send")
	}
	s.attachTransport = func(ctx context.Context, url, title, body, attach string) error {
		if s.apprise == "" {
			return fmt.Errorf("apprise is not installed")
		}
		return SendAttach(ctx, s.apprise, title, body, attach, url)
	}
	s.transport = func(ctx context.Context, url, title, body string) error {
		return s.attachTransport(ctx, url, title, body, "")
	}
	return s
}

// SetTransport replaces how messages leave the server. For tests: posters are dropped
// unless SetAttachTransport is used as well.
func (s *Service) SetTransport(t Transport) { s.transport, s.attachTransport = t, nil }

// SetAttachTransport replaces how messages with a poster leave the server. For tests.
func (s *Service) SetAttachTransport(t AttachTransport) { s.attachTransport = t }

// SetTempDir sets where fetched Plex posters wait for their send. For tests.
func (s *Service) SetTempDir(dir string) { s.tempDir = dir }

// Pusher sends Web Push to every device a user subscribed, saying how many took it.
// Satisfied by *push.Service.
type Pusher interface {
	SendToUserResult(ctx context.Context, userID int64, title, body, url string) (int, error)
}

// SetPusher wires Web Push delivery. allowed is checked before every push: a push
// connection belongs to the admin who made it, and stops if they're no longer staff.
func (s *Service) SetPusher(p Pusher, allowed func(ctx context.Context, userID int64) bool) {
	s.pusher, s.pushAllowed = p, allowed
}

// AppriseBin returns the path to the apprise binary ("" if not installed) — used by other
// modules (e.g. per-user request-ready pushes) to send directly.
func (s *Service) AppriseBin() string { return s.apprise }

const cols = `id, name, kind, url, enabled, config, options`

func scanConn(row interface{ Scan(...any) error }) (Connection, error) {
	var (
		c       Connection
		enabl   int
		config  string
		options string
	)
	if err := row.Scan(&c.ID, &c.Name, &c.Kind, &c.URL, &enabl, &config, &options); err != nil {
		return Connection{}, err
	}
	c.Enabled = enabl != 0
	c.Events = []string{}
	c.Config = json.RawMessage(config)
	c.Options = ParseOptions(options)
	return c, nil
}

// List returns all connections with their subscriptions (two queries, however many
// connections there are).
func (s *Service) List(ctx context.Context) ([]Connection, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+cols+` FROM notifications ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Connection
	at := map[int64]int{}
	for rows.Next() {
		c, err := scanConn(rows)
		if err != nil {
			return nil, err
		}
		at[c.ID] = len(out)
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	subs, err := s.db.QueryContext(ctx, `SELECT connection_id, event_key FROM notification_subscriptions ORDER BY connection_id, event_key`)
	if err != nil {
		return nil, err
	}
	defer subs.Close()
	for subs.Next() {
		var id int64
		var key string
		if err := subs.Scan(&id, &key); err != nil {
			return nil, err
		}
		if i, ok := at[id]; ok {
			out[i].Events = append(out[i].Events, key)
		}
	}
	return out, subs.Err()
}

// Get returns one connection.
func (s *Service) Get(ctx context.Context, id int64) (Connection, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+cols+` FROM notifications WHERE id = ?`, id)
	c, err := scanConn(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Connection{}, ErrNotFound
	}
	if err != nil {
		return Connection{}, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT event_key FROM notification_subscriptions WHERE connection_id = ? ORDER BY event_key`, id)
	if err != nil {
		return Connection{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return Connection{}, err
		}
		c.Events = append(c.Events, key)
	}
	return c, rows.Err()
}

// legacyFlags are the old per-event columns, kept in step for the four events they
// described so a rolled-back build still alerts as configured.
func legacyFlags(c Connection) (grab, imp, stream, buffering int) {
	return b2i(c.Subscribes("release.grabbed")),
		b2i(c.Subscribes("movie.imported") || c.Subscribes("episodes.imported")),
		b2i(c.Subscribes("plex.stream.started")),
		b2i(c.Subscribes("plex.buffering"))
}

// Create stores a new connection and its subscriptions together.
func (s *Service) Create(ctx context.Context, c Connection) (Connection, error) {
	grab, imp, stream, buf := legacyFlags(c)
	var id int64
	err := store.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`INSERT INTO notifications (name, kind, url, on_grab, on_import, on_stream, on_buffering, enabled, config, options) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			c.Name, c.Kind, c.URL, grab, imp, stream, buf, b2i(c.Enabled), configOrEmpty(c.Config), c.Options.encode())
		if err != nil {
			return err
		}
		if id, err = res.LastInsertId(); err != nil {
			return err
		}
		return writeEvents(ctx, tx, id, c.Events)
	})
	if err != nil {
		return Connection{}, err
	}
	return s.Get(ctx, id)
}

// Update changes a connection and replaces its subscriptions, together.
func (s *Service) Update(ctx context.Context, id int64, c Connection) error {
	grab, imp, stream, buf := legacyFlags(c)
	return store.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`UPDATE notifications SET name = ?, kind = ?, url = ?, on_grab = ?, on_import = ?, on_stream = ?, on_buffering = ?, enabled = ?, config = ?, options = ? WHERE id = ?`,
			c.Name, c.Kind, c.URL, grab, imp, stream, buf, b2i(c.Enabled), configOrEmpty(c.Config), c.Options.encode(), id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		if !c.Enabled {
			// Switched off: what's still waiting would never go, so say so in its log.
			if err := failQueued(ctx, tx, id); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM notification_subscriptions WHERE connection_id = ?`, id); err != nil {
			return err
		}
		return writeEvents(ctx, tx, id, c.Events)
	})
}

func writeEvents(ctx context.Context, tx *sql.Tx, id int64, events []string) error {
	for _, key := range events {
		if _, err := tx.ExecContext(ctx,
			`INSERT OR IGNORE INTO notification_subscriptions (connection_id, event_key) VALUES (?, ?)`, id, key); err != nil {
			return err
		}
	}
	return nil
}

// Delete removes a connection; its subscriptions go with it (ON DELETE CASCADE).
func (s *Service) Delete(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM notifications WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// Test sends a sample message to a connection to verify it works. It sends straight
// away rather than through the queue, so the answer is the real outcome; a saved
// connection's Test is also recorded in its delivery log.
//
// event names a catalog event to send a realistic sample of ("" or an unknown key: a plain
// "this connection works"). A webhook gets that event's whole payload with made-up values
// and "test": true — what n8n's "Listen for test event" needs to map its fields; a chat
// connection gets the event's message, its title marked as a test.
func (s *Service) Test(ctx context.Context, c Connection, event string) error {
	m := Message{Title: "Arrmada", Body: "✅ Test notification — this connection works.", Link: "/settings/alerts"}
	key := "test"
	var data map[string]any
	if def, ok := Lookup(event); ok {
		sample := WebhookSample(event)
		if fm, ok := def.Format(sample); ok {
			m, key, data = fm, event, sample
		}
	}
	hook := webhookSend{event: key, id: "test-" + strconv.FormatInt(s.now().UnixNano(), 36), at: s.now()}
	if IsWebhook(c) {
		b, err := buildWebhookPayload(webhookInput{key: key, data: data, msg: m, base: s.publicURL(ctx), at: hook.at, test: true})
		if err != nil {
			return err
		}
		hook.payload = b
	} else if key != "test" {
		m.Title = "Test · " + m.Title
	}
	err := s.deliver(ctx, c, m, hook)
	if c.ID > 0 {
		s.recordTest(context.WithoutCancel(ctx), c, m, err)
	}
	return err
}

// webhookSend is what a webhook connection's send needs beyond the message: the payload
// built when the alert was queued (nil: build one from the message), the event, the
// delivery's id for the X-Arrmada-Delivery header, and when it was queued.
type webhookSend struct {
	payload []byte
	event   string
	id      string
	at      time.Time
}

// Run subscribes to every bus topic the catalog names and dispatches each event until
// ctx is cancelled. Start it once at boot, after any Register calls.
func (s *Service) Run(ctx context.Context) {
	byTopic := topics()
	names := make([]string, 0, len(byTopic))
	for t := range byTopic {
		names = append(names, t)
	}
	events, cancel := s.bus.Subscribe(names...)
	defer cancel()
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-events:
			if !ok {
				return
			}
			data := payload(ev.Data)
			for _, def := range byTopic[ev.Topic] {
				if m, ok := def.Format(data); ok {
					if _, err := s.dispatch(ctx, def.Key, "", m, data); err != nil && ctx.Err() == nil {
						s.log.Warn("notify: couldn't dispatch an alert", "event", def.Key, "err", err)
					}
				}
			}
		}
	}
}

// Emit formats a catalog event from its payload and queues it — for producers that
// call the alerts directly instead of publishing a bus topic. Unknown keys and payloads
// Format turns down send nothing.
func (s *Service) Emit(ctx context.Context, key string, data map[string]any) (int, error) {
	return s.EmitOnce(ctx, key, "", data)
}

// EmitOnce is Emit with a dedupe key (see DispatchOnce).
func (s *Service) EmitOnce(ctx context.Context, key, dedupe string, data map[string]any) (int, error) {
	def, ok := Lookup(key)
	if !ok {
		return 0, fmt.Errorf("unknown alert event %q", key)
	}
	m, ok := def.Format(data)
	if !ok {
		return 0, nil
	}
	return s.dispatch(ctx, key, dedupe, m, data)
}

// deliverPush sends a push connection's message to its user's devices; a tap opens
// the message's link (the dashboard when it has none).
func (s *Service) deliverPush(ctx context.Context, c Connection, m Message) error {
	uid := c.PushUserID()
	if s.pusher == nil {
		return errors.New("push isn't available")
	}
	if uid <= 0 || s.pushAllowed == nil || !s.pushAllowed(ctx, uid) {
		return errors.New("this push connection's account can no longer receive alerts")
	}
	link := m.Link
	if link == "" {
		link = "/"
	}
	_, err := s.pusher.SendToUserResult(ctx, uid, m.Title, m.Body, link)
	return err
}

func plural(n int64) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// deliver sends a notification to one connection: Web Push for a push connection, a JSON
// POST for an n8n / Webhook one, Apprise for everything else. The error never quotes the
// URL.
func (s *Service) deliver(ctx context.Context, c Connection, m Message, hook webhookSend) error {
	if c.Kind == KindWebPush {
		return s.deliverPush(ctx, c, m)
	}
	if IsWebhook(c) {
		body := hook.payload
		if len(body) == 0 {
			body = fallbackWebhookPayload(hook.event, m, hook.at, s.publicURL(ctx))
		}
		return s.deliverWebhook(ctx, c, body, hook.event, hook.id)
	}
	if c.URL == "" {
		return fmt.Errorf("no Apprise URL configured")
	}
	var err error
	if s.attachTransport != nil {
		arg, done := s.resolveAttach(ctx, m.Attach)
		err = s.attachTransport(ctx, c.URL, m.Title, m.Body, arg)
		done() // the poster file goes after every attempt, sent or not
	} else {
		err = s.transport(ctx, c.URL, m.Title, m.Body)
	}
	if err != nil {
		return errors.New(Redact(err.Error(), c.URL))
	}
	return nil
}

// Send delivers one notification through the apprise CLI to one or more Apprise URLs.
func Send(ctx context.Context, appriseBin, title, body string, urls ...string) error {
	return SendAttach(ctx, appriseBin, title, body, "", urls...)
}

// SendAttach is Send with an attachment ("" for none): a poster URL from one of the
// allowed image hosts, or a local file.
func SendAttach(ctx context.Context, appriseBin, title, body, attach string, urls ...string) error {
	if appriseBin == "" {
		return fmt.Errorf("apprise is not installed")
	}
	cmd := toolrun.CommandTimeout(ctx, 20*time.Second, toolrun.Normal, appriseBin, appriseArgs(title, body, attach, urls)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		// apprise -v can echo the URL it failed on; the reason is wanted, the token isn't.
		return fmt.Errorf("apprise: %v (%s)", err, trim(Redact(string(out), urls...)))
	}
	return nil
}

// appriseArgs builds the apprise CLI argument list. The "--" separator terminates option
// parsing so a stored URL can never be interpreted as an apprise CLI flag (e.g. a URL
// crafted to start with "-" smuggling in --config/--attach behavior). An attachment goes
// before it, joined to its flag ("--attach=…") so it's read as the flag's value whatever
// it starts with.
func appriseArgs(title, body, attach string, urls []string) []string {
	args := []string{"-v", "-t", title, "-b", body} // -v surfaces the failure reason on non-zero exit
	if attach != "" {
		args = append(args, "--attach="+attach)
	}
	args = append(args, "--")
	return append(args, urls...)
}

// appriseSchemes is the allowlist of Apprise notification URL schemes accepted by
// ValidateAppriseURL. The generic delivery schemes (json/form/xml/webhook and their TLS
// variants) can point the server at any host, internal ones included. That's fine for
// the admin's own connections; requesters' personal URLs go through the stricter
// ValidateUserAppriseURL (ssrf.go), which refuses them.
var appriseSchemes = map[string]bool{
	"discord": true, "telegram": true, "tgram": true, "slack": true,
	"mailto": true, "mailtos": true,
	"pover": true, "pushover": true,
	"gotify": true, "gotifys": true,
	"ntfy": true, "ntfys": true,
	"matrix": true, "matrixs": true,
	"signal": true, "signals": true,
	"json": true, "jsons": true,
	"form": true, "forms": true,
	"xml": true, "xmls": true,
	"webhook": true, "webhooks": true,
	"twilio":  true,
	"apprise": true, "apprises": true,
	"pbul": true, "pushbullet": true,
	"home-assistant": true, "hassio": true,
}

// ValidateAppriseURL rejects strings that are not a plausible Apprise notification URL:
// anything starting with "-" (could read as a CLI option), anything with whitespace or a
// second "scheme://" in it (apprise splits those into several URLs, which would smuggle a
// second target past these checks), and any scheme outside the allowlist above.
//
// The scheme is split off by hand rather than with url.Parse: real Apprise URLs aren't
// all RFC 3986 — a Telegram bot token ("tgram://123456:ABC…/chat") reads as a bad port.
func ValidateAppriseURL(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return errors.New("notification URL is empty")
	}
	if strings.HasPrefix(raw, "-") {
		return errors.New("notification URL must not start with '-'")
	}
	if strings.IndexFunc(raw, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return errors.New("notification URL must not contain spaces")
	}
	scheme, rest, ok := strings.Cut(raw, "://")
	if !ok || scheme == "" {
		return errors.New("notification URL must include a scheme (e.g. discord://…)")
	}
	scheme = strings.ToLower(scheme)
	if !appriseSchemes[scheme] {
		return fmt.Errorf("unsupported notification scheme %q", scheme)
	}
	if rest == "" {
		return errors.New("notification URL has nothing after " + scheme + "://")
	}
	if strings.Contains(rest, "://") {
		return errors.New("one connection takes one URL — add another connection for a second one")
	}
	return nil
}

func trim(s string) string {
	if len(s) > 200 {
		return s[:200]
	}
	return s
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}
