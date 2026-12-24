// Package daemon keeps the tunnel in the state the owner chose, repairs it
// periodically and serves a small web page and JSON API on the LAN.
package daemon

import (
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/devXpro/backpocket/internal/atomicfile"
	"github.com/devXpro/backpocket/internal/auth"
	"github.com/devXpro/backpocket/internal/clients"
	"github.com/devXpro/backpocket/internal/firewall"
	"github.com/devXpro/backpocket/internal/profiles"
	"github.com/devXpro/backpocket/internal/shaper"
	"github.com/devXpro/backpocket/internal/tunnel"
	"github.com/devXpro/backpocket/internal/wgconf"
)

// Wire names. The old ones (deprecated) are still accepted, because Pocket
// Router 1.0.6 sends them: it reads the session from the homenet_session
// cookie in the login's Set-Cookie and sends X-Homenet on every request.
const (
	sessionCookie    = "backpocket_session"
	oldSessionCookie = "homenet_session"
	csrfHeader       = "X-Backpocket"
	oldCSRFHeader    = "X-Homenet"
)

// Verifier checks the owner's password (auth.StockVerifier on the router).
type Verifier interface{ Verify(password string) error }

//go:embed index.html
var indexHTML []byte

// i18nFS holds the page's strings, one JSON file per language (web/i18n/README.md).
//
//go:embed web/i18n/*.json
var i18nFS embed.FS

// ErrNoProfile means the tunnel is to be on while no profile is active.
var ErrNoProfile = errors.New("no profile selected")

// ApplyError means the owner's choice was saved but applying it failed. LAN
// traffic stays held and the watchdog keeps retrying.
type ApplyError struct{ Err error }

func (e *ApplyError) Error() string { return e.Err.Error() }
func (e *ApplyError) Unwrap() error { return e.Err }

// Daemon owns the desired state and applies it. All fields are set before Load.
type Daemon struct {
	Cfg         tunnel.Config
	ProfilePath string // legacy single profile, imported once as "Home"
	StatePath   string
	Profiles    *profiles.Store
	Runner      firewall.Runner
	Dev         tunnel.Device
	Resolve     tunnel.Resolver
	Now         func() time.Time
	Stale       time.Duration // handshake age after which the endpoint is re-resolved
	Log         *log.Logger
	Verifier    Verifier         // nil together with Sessions disables the login (tests only)
	Sessions    *auth.Sessions   // browser sessions
	Clients     *clients.Tracker // per-device traffic; nil answers 404 on /api/v1/clients
	Shaper      *shaper.Shaper   // per-device speed limits; may be nil with Clients
	System      *System          // version, updates, uninstall; nil answers 404 on /api/v1/system

	tunnelOn atomic.Bool // mirrors enabled for TunnelOn, without d.mu

	mu        sync.Mutex // guards the fields below and Profiles
	enabled   bool
	profile   string // active profile id, "" for none
	lastErr   string
	changedAt time.Time

	qrMu sync.Mutex // one QR decode at a time: bounds memory on the router
}

// persisted is state.json. deploy/start.sh greps it for `"enabled": *true` to
// arm the kill switch early at boot; older binaries read only "enabled".
type persisted struct {
	Enabled bool   `json:"enabled"`
	Profile string `json:"profile"`
}

// Load reads the persisted state (a missing file means off) and the profile
// store, and imports the legacy profile on the first start.
func (d *Daemon) Load() error {
	var s persisted
	b, err := os.ReadFile(d.StatePath)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return err
	default:
		if err := json.Unmarshal(b, &s); err != nil {
			return fmt.Errorf("%s: %w", d.StatePath, err)
		}
	}
	if err := d.Profiles.Load(); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.enabled, d.profile = s.Enabled, s.Profile
	d.tunnelOn.Store(d.enabled)
	if err := d.importLegacy(); err != nil {
		return err
	}
	if _, ok := d.Profiles.Get(d.profile); d.profile != "" && !ok {
		d.Log.Printf("active profile %q is not in the store; none is active", d.profile)
		d.profile = ""
	}
	return nil
}

// importLegacy imports the single profile of older versions (-profile,
// /data/backpocket/profile.conf by default) as "Home" and makes it active. It
// runs only while the store has never been written, so a profile the owner
// deleted does not come back. The file stays where it is, for the old binary.
// The state is saved before the store: a crash in between repeats the import
// instead of leaving the tunnel without an active profile.
func (d *Daemon) importLegacy() error {
	if d.Profiles.Initialized() || d.ProfilePath == "" {
		return nil
	}
	b, err := os.ReadFile(d.ProfilePath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err == nil {
		_, err = profiles.ParseConfig(b)
	}
	if err != nil {
		d.Log.Printf("legacy profile %s not imported: %v", d.ProfilePath, err)
		return nil
	}
	id, err := d.Profiles.NewID()
	if err != nil {
		return err
	}
	if err := d.save(d.enabled, id); err != nil {
		return fmt.Errorf("save state: %w", err)
	}
	d.profile = id
	if _, err := d.Profiles.Insert(id, "Home", b); err != nil {
		return fmt.Errorf("import %s: %w", d.ProfilePath, err)
	}
	d.Log.Printf("imported %s as profile %s (Home), now active; the file stays for older binaries", d.ProfilePath, id)
	return nil
}

func (d *Daemon) save(on bool, profile string) error {
	b, err := json.Marshal(persisted{Enabled: on, Profile: profile})
	if err != nil {
		return err
	}
	return atomicfile.Write(d.StatePath, append(b, '\n'), 0o600)
}

// SetTunnel persists the owner's choice and applies it at once. A non-empty
// id also makes that profile the active one; switching it while the tunnel is
// on never lets LAN traffic out (tunnel.Switch). It returns
// profiles.ErrNotFound or ErrNoProfile without changing anything, and an
// *ApplyError when the choice was saved but applying it failed.
func (d *Daemon) SetTunnel(on bool, id string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	next := d.profile
	if id != "" {
		if _, ok := d.Profiles.Get(id); !ok {
			return profiles.ErrNotFound
		}
		next = id
	}
	if on && next == "" {
		return ErrNoProfile
	}
	if err := d.save(on, next); err != nil {
		return fmt.Errorf("save state: %w", err)
	}
	if d.enabled != on || d.profile != next {
		d.changedAt = d.Now()
		d.Log.Printf("tunnel switched %s, profile %s", map[bool]string{true: "on", false: "off"}[on], d.describe(next))
	}
	d.enabled, d.profile = on, next
	d.tunnelOn.Store(on)
	if err := d.applyLocked(true); err != nil {
		return &ApplyError{Err: err}
	}
	return nil
}

func (d *Daemon) describe(id string) string {
	if m, ok := d.Profiles.Get(id); ok {
		return fmt.Sprintf("%s (%s)", m.ID, m.Name)
	}
	return "none"
}

// TunnelOn reports the owner's switch without waiting for a running apply.
func (d *Daemon) TunnelOn() bool { return d.tunnelOn.Load() }

// Tick applies the desired state; the run loop calls it periodically.
func (d *Daemon) Tick() {
	d.mu.Lock()
	defer d.mu.Unlock()
	_ = d.applyLocked(false)
}

// applyLocked brings the system to the desired state. full=true is a switch
// (owner's toggle, profile change or daemon start): tunnel.Switch, then the
// LAN connections are flushed so none keeps its old path, also when the
// switch failed: a flow that Qualcomm IPA offloaded before the kill switch
// was armed would otherwise keep running in hardware. full=false only
// repairs and never cuts connections. With the tunnel on and no usable
// profile, LAN traffic is held (fail closed).
func (d *Daemon) applyLocked(full bool) error {
	var err error
	if d.enabled {
		var p *wgconf.Profile
		switch p, err = d.activeProfile(); {
		case err != nil:
			if herr := tunnel.Hold(d.Runner, d.Cfg); herr != nil {
				err = fmt.Errorf("%w (hold: %w)", err, herr)
			}
		case full:
			err = tunnel.Switch(d.Runner, d.Dev, d.Resolve, d.Cfg, p)
		default:
			err = tunnel.Repair(d.Runner, d.Dev, d.Resolve, d.Cfg, p, d.Now(), d.Stale)
		}
		if full {
			d.Log.Printf("flushed LAN connections %v", tunnel.FlushLAN(d.Runner, d.Cfg.LAN))
		}
	} else if s := tunnel.GetStatus(d.Runner, d.Dev, d.Cfg, d.Now()); s.Link || s.KillSwitch || s.KillSwitchIPv6 || s.Steering {
		tunnel.Down(d.Runner, d.Cfg)
		d.Log.Printf("flushed LAN connections %v", tunnel.FlushLAN(d.Runner, d.Cfg.LAN))
	}
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	if msg != d.lastErr {
		if msg != "" {
			d.Log.Printf("error: %s", msg)
		} else {
			d.Log.Printf("recovered")
		}
		d.lastErr = msg
	}
	return err
}

func (d *Daemon) activeProfile() (*wgconf.Profile, error) {
	if d.profile == "" {
		return nil, ErrNoProfile
	}
	return d.Profiles.Profile(d.profile)
}

// Run applies the saved state in full once (as after a boot), then repairs
// every interval until stop is closed.
func (d *Daemon) Run(interval time.Duration, stop <-chan struct{}) {
	_ = d.Start()
	d.Watch(interval, stop)
}

// Start applies the saved state in full, as after a boot. The error says why
// the apply failed (LAN traffic is then held, and the watchdog retries).
func (d *Daemon) Start() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.applyLocked(true)
}

// Watch repairs every interval until stop is closed.
func (d *Daemon) Watch(interval time.Duration, stop <-chan struct{}) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			d.Tick()
		}
	}
}

// View is the JSON status served to the page and API clients.
type View struct {
	Enabled       bool            `json:"enabled"`
	State         string          `json:"state"` // off | connected | connecting
	Tunnel        tunnel.Status   `json:"tunnel"`
	Profile       *wgconf.Summary `json:"profile,omitempty"` // the active profile
	ActiveProfile *ProfileRef     `json:"active_profile,omitempty"`
	LastError     string          `json:"last_error,omitempty"`
	ChangedAt     string          `json:"changed_at,omitempty"`
}

// ProfileRef names the active profile in the status.
type ProfileRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Status reads the live state.
func (d *Daemon) Status() View {
	d.mu.Lock()
	defer d.mu.Unlock()
	v := View{Enabled: d.enabled, LastError: d.lastErr, Tunnel: tunnel.GetStatus(d.Runner, d.Dev, d.Cfg, d.Now())}
	if !d.changedAt.IsZero() {
		v.ChangedAt = d.changedAt.UTC().Format(time.RFC3339)
	}
	if m, ok := d.Profiles.Get(d.profile); ok {
		v.ActiveProfile = &ProfileRef{ID: m.ID, Name: m.Name}
		if p, err := d.Profiles.Profile(m.ID); err == nil {
			s := p.Summary()
			v.Profile = &s
		}
	}
	fresh := v.Tunnel.LastHandshake != "" && time.Duration(v.Tunnel.HandshakeAgeS)*time.Second < d.Stale
	switch {
	case !d.enabled:
		v.State = "off"
	case v.Tunnel.Link && fresh:
		v.State = "connected"
	default:
		v.State = "connecting" // kill switch holds LAN traffic until the handshake succeeds
	}
	return v
}

// Handler serves the page and the API. hosts lists the accepted Host header
// values (DNS rebinding guard; none accepts any); state changes also need the
// X-Backpocket header (or the old X-Homenet), which a foreign web page cannot
// send to us without a CORS preflight.
func (d *Daemon) Handler(hosts ...string) http.Handler {
	allowed := map[string]bool{}
	for _, h := range hosts {
		allowed[h] = true
	}
	return d.HandlerFor(func(host string) bool { return len(allowed) == 0 || allowed[host] })
}

// HandlerFor is Handler with a Host check that may change while it runs: the
// page follows the LAN's address.
func (d *Daemon) HandlerFor(hostOK func(host string) bool) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(indexHTML)
	})
	// The page's strings per language, same origin and no session: the sign-in form needs them too.
	mux.HandleFunc("GET /i18n/{file}", func(w http.ResponseWriter, r *http.Request) {
		b, err := i18nFS.ReadFile("web/i18n/" + r.PathValue("file"))
		if err != nil {
			writeError(w, http.StatusNotFound, "not_found", "not found")
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(b)
	})
	mux.HandleFunc("POST /api/v1/login", func(w http.ResponseWriter, r *http.Request) {
		if !d.csrfOK(w, r) {
			return
		}
		var req struct {
			Password string `json:"password"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&req); err != nil || req.Password == "" {
			writeError(w, http.StatusBadRequest, "password_required", "password required")
			return
		}
		if d.Sessions == nil {
			writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
			return
		}
		if !d.checkPassword(w, r, req.Password, "login") {
			return
		}
		token, err := d.Sessions.New()
		if err != nil {
			writeError(w, http.StatusInternalServerError, "internal", "cannot create session")
			return
		}
		d.Log.Printf("login: ok from %s", r.RemoteAddr)
		// One session under both names. The old name goes first: app 1.0.6 takes the first matching
		// cookie of the joined Set-Cookie header.
		for _, name := range []string{oldSessionCookie, sessionCookie} {
			http.SetCookie(w, &http.Cookie{Name: name, Value: token, Path: "/", HttpOnly: true,
				SameSite: http.SameSiteStrictMode, MaxAge: int(d.Sessions.TTL / time.Second)})
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	mux.HandleFunc("POST /api/v1/logout", func(w http.ResponseWriter, r *http.Request) {
		if !d.csrfOK(w, r) {
			return
		}
		for _, name := range []string{oldSessionCookie, sessionCookie} {
			if c, err := r.Cookie(name); err == nil && d.Sessions != nil {
				d.Sessions.Drop(c.Value)
			}
			http.SetCookie(w, &http.Cookie{Name: name, Value: "", Path: "/", MaxAge: -1})
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	mux.HandleFunc("GET /api/v1/status", func(w http.ResponseWriter, r *http.Request) {
		if !d.authed(w, r) {
			return
		}
		writeJSON(w, http.StatusOK, d.Status())
	})
	mux.HandleFunc("POST /api/v1/tunnel", func(w http.ResponseWriter, r *http.Request) {
		if !d.csrfOK(w, r) || !d.authed(w, r) {
			return
		}
		var req struct {
			Enabled *bool   `json:"enabled"`
			Profile *string `json:"profile"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&req); err != nil || req.Enabled == nil {
			writeError(w, http.StatusBadRequest, "bad_request", `body must be {"enabled": true|false}`)
			return
		}
		id := ""
		if req.Profile != nil {
			id = *req.Profile
		}
		err := d.SetTunnel(*req.Enabled, id)
		var applyErr *ApplyError
		switch {
		case err == nil:
			writeJSON(w, http.StatusOK, d.Status())
		case errors.As(err, &applyErr):
			writeJSON(w, http.StatusBadGateway, d.Status()) // state is saved; the watchdog keeps retrying
		case errors.Is(err, profiles.ErrNotFound):
			writeError(w, http.StatusNotFound, "not_found", "profile not found")
		case errors.Is(err, ErrNoProfile):
			writeError(w, http.StatusConflict, "no_profile", "no profile selected: pick one first")
		default:
			writeError(w, http.StatusInternalServerError, "internal", err.Error())
		}
	})
	mux.HandleFunc("GET /api/v1/profiles", d.listProfiles)
	mux.HandleFunc("POST /api/v1/profiles", d.createProfile)
	mux.HandleFunc("PATCH /api/v1/profiles/{id}", d.renameProfile)
	mux.HandleFunc("DELETE /api/v1/profiles/{id}", d.deleteProfile)
	mux.HandleFunc("GET /api/v1/clients", d.listClients)
	mux.HandleFunc("POST /api/v1/clients/reset", d.resetClient)
	mux.HandleFunc("POST /api/v1/clients/limit", d.limitClient)
	mux.HandleFunc("GET /api/v1/system", d.getSystem)
	mux.HandleFunc("POST /api/v1/system/update/check", d.checkUpdate)
	mux.HandleFunc("POST /api/v1/system/update/install", d.installUpdate)
	mux.HandleFunc("PUT /api/v1/system/settings", d.putSettings)
	mux.HandleFunc("POST /api/v1/system/uninstall", d.uninstall)
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotFound, "not_found", "not found")
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !hostOK(r.Host) {
			writeError(w, http.StatusMisdirectedRequest, "unknown_host", "unknown host")
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// csrfOK requires the X-Backpocket header (or the old X-Homenet) on
// state-changing requests.
func (d *Daemon) csrfOK(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get(csrfHeader) != "1" && r.Header.Get(oldCSRFHeader) != "1" {
		writeError(w, http.StatusForbidden, "missing_header", "missing X-Backpocket header")
		return false
	}
	return true
}

// authed requires a live session cookie (either name), unless the login is
// disabled.
func (d *Daemon) authed(w http.ResponseWriter, r *http.Request) bool {
	if d.Sessions == nil {
		return true
	}
	for _, name := range []string{sessionCookie, oldSessionCookie} {
		if c, err := r.Cookie(name); err == nil && d.Sessions.Valid(c.Value) {
			return true
		}
	}
	writeError(w, http.StatusUnauthorized, "login_required", "login required")
	return false
}

// apiError is the body of every error response.
type apiError struct {
	Error string `json:"error"`
	Code  string `json:"code"`
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, apiError{Error: msg, Code: code})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
