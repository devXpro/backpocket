package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The data is made up: example.net names, documentation addresses and
// locally administered MACs, so screenshots show nothing real.

var langFile = regexp.MustCompile(`^[A-Za-z-]+\.json$`)

var updateStates = []string{"idle", "checking", "available", "downloading", "installing", "failed", "rolled_back", "needs_setup"}

type amount struct {
	Down float64 `json:"down"`
	Up   float64 `json:"up"`
}

type limit struct {
	DownKbps int `json:"down_kbps"`
	UpKbps   int `json:"up_kbps"`
}

type client struct {
	MAC      string  `json:"mac"`
	Name     string  `json:"name,omitempty"`
	Online   bool    `json:"online"`
	Iface    string  `json:"iface"`
	Band     string  `json:"band"`
	Guest    bool    `json:"guest"`
	DownBps  float64 `json:"down_bytes_per_s"`
	UpBps    float64 `json:"up_bytes_per_s"`
	Today    amount  `json:"today"`
	Month    amount  `json:"month"`
	Since    string  `json:"counting_since"`
	Limit    *limit  `json:"limit,omitempty"`
	Self     bool    `json:"self,omitempty"` // only in the list, as on the router
	baseDown float64 // typical speed, bytes/s
	baseUp   float64
}

type summary struct {
	Address   string   `json:"address"`
	DNS       string   `json:"dns,omitempty"`
	PeerKey   string   `json:"peer_public_key"`
	PSK       bool     `json:"has_preshared_key"`
	Endpoint  string   `json:"endpoint"`
	Allowed   []string `json:"allowed_ips"`
	Keepalive int      `json:"persistent_keepalive_s,omitempty"`
	Full      bool     `json:"full_tunnel"`
}

type profile struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	Active  bool     `json:"active"`
	Created string   `json:"created_at"`
	Summary *summary `json:"summary"`
}

type fake struct {
	password string
	hookLeft bool
	now      func() time.Time

	mu        sync.Mutex
	sessions  map[string]bool
	wrong     int
	lockedTil time.Time
	enabled   bool
	active    string
	profiles  []*profile
	rx, tx    float64
	clients   []*client
	ownMAC    string // the device the page is "used from": its limit floor is 500 kbit/s
	limits    map[string]any
	last      time.Time // the last traffic step
	started   time.Time

	channel  string
	auto     bool
	update   string
	percent  int       // a frozen download progress; -1 moves with time
	dlStart  time.Time // when the moving download began
	checkEnd time.Time
}

func newFake(password string, hookLeft bool, now func() time.Time) *fake {
	t := now()
	since := time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.Local).UTC().Format(time.RFC3339)
	gb := float64(1 << 30)
	f := &fake{
		password: password, hookLeft: hookLeft, now: now,
		sessions: map[string]bool{}, enabled: true, rx: 3.42 * gb, tx: 0.61 * gb,
		ownMAC: "3A:5C:91:0E:7B:21", limits: map[string]any{"state": "active", "accelerator": false},
		last: t, started: t.Add(-26*time.Hour - 14*time.Minute), channel: "stable", percent: -1,
	}
	f.profiles = []*profile{
		{ID: "k3j5h2ab", Name: "Home", Created: "2026-12-04T10:00:00Z",
			Summary: &summary{Address: "10.5.5.7/32", DNS: "10.5.5.1", PeerKey: "pZ3nJ7u0kq9cL1sV8xR2tY4wE6aB5dF7gH9jK1mN3oQ=",
				Endpoint: "home.example.net:51820", Allowed: []string{"0.0.0.0/0"}, Keepalive: 25, Full: true}},
		{ID: "q7rn2mxa", Name: "Parents", Created: "2026-12-09T18:20:00Z",
			Summary: &summary{Address: "10.7.7.2/32", DNS: "10.7.7.1", PeerKey: "rT5yU7iO9pA1sD3fG5hJ7kL9zX1cV3bN5mQ7wE9rT1y=",
				Endpoint: "parents.example.net:51820", Allowed: []string{"0.0.0.0/0"}, Full: true}},
		{ID: "x2bd4kpw", Name: "Office", Created: "2026-12-15T08:45:00Z",
			Summary: &summary{Address: "172.20.1.14/32", PeerKey: "aS2dF4gH6jK8lZ0xC2vB4nM6qW8eR0tY2uI4oP6aS8d=",
				Endpoint: "vpn.office.example.net:51820", Allowed: []string{"172.20.0.0/16"}, Full: false}},
	}
	f.active = "k3j5h2ab"
	c := func(mac, name, band string, guest, online bool, down, up, month float64, l *limit) *client {
		v := &client{MAC: mac, Name: name, Online: online, Band: band, Guest: guest, Since: since, Limit: l,
			baseDown: down, baseUp: up, Month: amount{Down: month * gb * .93, Up: month * gb * .07}}
		v.Today = amount{Down: v.Month.Down / 9, Up: v.Month.Up / 9}
		if online {
			v.Iface = map[string]string{"2.4g": "wlan0", "5g": "wlan2"}[band]
			if guest {
				v.Iface = "wlan3"
			}
		}
		return v
	}
	f.clients = []*client{
		c(f.ownMAC, "iPhone 15 Pro", "5g", false, true, 420e3, 36e3, 18.4, nil),
		c("A6:13:7F:42:C0:9D", "MacBook Pro", "5g", false, true, 3.1e6, 210e3, 46.2, nil),
		c("5E:88:20:D1:3B:64", "iPad Anna", "5g", false, true, 245e3, 9e3, 12.1, &limit{DownKbps: 2000}),
		c("12:4F:B6:7A:E9:05", "Pixel 8", "2.4g", false, true, 300, 150, 3.2, nil),
		c("FA:21:6C:93:58:D7", "Living Room TV", "5g", false, true, 610e3, 14e3, 61.5, &limit{DownKbps: 5000, UpKbps: 1000}),
		c("2E:B0:47:19:A2:6C", "Galaxy Tab S9", "5g", true, true, 82e3, 12e3, 1.4, nil),
		c("9A:7D:E3:05:61:B8", "Kindle", "", false, false, 0, 0, 0.12, nil),
		c("6E:C4:0B:8F:27:3A", "", "", false, false, 0, 0, 0.64, nil),
	}
	return f
}

func (f *fake) setUpdate(state string, percent int) error {
	if !slices.Contains(updateStates, state) {
		return fmt.Errorf("unknown update state %q: one of %v", state, updateStates)
	}
	f.update, f.percent, f.dlStart, f.checkEnd = state, percent, f.now(), f.now().Add(1500*time.Millisecond)
	return nil
}

// step moves the live numbers on: speeds wobble, counters and the tunnel's
// bytes grow with them.
func (f *fake) step() {
	t := f.now()
	dt := t.Sub(f.last).Seconds()
	f.last = t
	sec := float64(t.UnixMilli()) / 1000
	for i, c := range f.clients {
		if !c.Online {
			c.DownBps, c.UpBps = 0, 0
			continue
		}
		w := 0.75 + 0.25*math.Sin(sec/3+float64(i)*1.7) + 0.1*math.Sin(sec*1.3+float64(i))
		c.DownBps, c.UpBps = math.Round(c.baseDown*w), math.Round(c.baseUp*w)
		if c.Limit != nil && c.Limit.DownKbps > 0 {
			c.DownBps = math.Round(math.Min(c.DownBps, float64(c.Limit.DownKbps)*125*.97))
		}
		if c.Limit != nil && c.Limit.UpKbps > 0 {
			c.UpBps = math.Round(math.Min(c.UpBps, float64(c.Limit.UpKbps)*125*.97))
		}
		c.Today.Down += c.DownBps * dt
		c.Today.Up += c.UpBps * dt
		c.Month.Down += c.DownBps * dt
		c.Month.Up += c.UpBps * dt
		if f.enabled {
			f.rx += c.DownBps * dt
			f.tx += c.UpBps * dt
		}
	}
}

func (f *fake) status() map[string]any {
	t := f.now()
	v := map[string]any{"enabled": f.enabled, "state": "off"}
	tun := map[string]any{"link": false, "kill_switch": false, "kill_switch_ipv6": false, "steering": false, "rx_bytes": 0, "tx_bytes": 0}
	if p := f.find(f.active); p != nil {
		v["profile"] = p.Summary
		v["active_profile"] = map[string]string{"id": p.ID, "name": p.Name}
	}
	if f.enabled {
		age := int(t.Unix() % 120)
		v["state"] = "connected"
		tun = map[string]any{"link": true, "kill_switch": true, "kill_switch_ipv6": true, "steering": true, "endpoint": "203.0.113.7:51820",
			"last_handshake": t.Add(-time.Duration(age) * time.Second).UTC().Format(time.RFC3339), "handshake_age_s": age,
			"rx_bytes": int64(f.rx), "tx_bytes": int64(f.tx)}
	}
	v["tunnel"] = tun
	return v
}

func (f *fake) find(id string) *profile {
	for _, p := range f.profiles {
		if p.ID == id {
			return p
		}
	}
	return nil
}

func (f *fake) system() map[string]any {
	t := f.now()
	offer := map[string]any{"version": "1.0.1", "size": 8655841, "notes_url": "https://github.com/devXpro/backpocket/releases/tag/v1.0.1",
		"date": t.Add(-5 * time.Hour).UTC().Format(time.RFC3339), "prerelease": f.channel == "beta"}
	u := map[string]any{"state": f.update, "checked_at": t.Add(-20 * time.Minute).UTC().Format(time.RFC3339),
		"last": map[string]any{"kind": "installed", "version": "1.0.0", "from": "0.9.4", "at": t.Add(-72 * time.Hour).UTC().Format(time.RFC3339)}}
	if f.update == "checking" && t.After(f.checkEnd) {
		f.update = "available"
	}
	if f.update == "downloading" {
		pct := float64(f.percent)
		if f.percent < 0 {
			pct = t.Sub(f.dlStart).Seconds() * 100 / 20 // a 20 s download
		}
		if pct >= 100 {
			f.update = "installing"
		} else {
			u["downloaded"] = int64(8655841 * pct / 100)
		}
	}
	u["state"] = f.update
	switch f.update {
	case "available", "downloading", "installing", "checking":
		if f.update != "checking" {
			u["available"] = offer
		}
	case "failed":
		u["available"] = offer
		u["reason"] = "no connection to github.com"
	case "rolled_back":
		u["rolled_back_from"] = "1.0.1"
		u["reason"] = "the new build did not answer within 60 s"
		u["last"] = map[string]any{"kind": "rolled_back", "version": "1.0.1", "from": "1.0.0", "reason": "it did not start", "at": t.Add(-3 * time.Minute).UTC().Format(time.RFC3339)}
	case "needs_setup":
		offer["version"] = "1.1.0"
		offer["needs_setup"] = true
		offer["notes_url"] = "https://github.com/devXpro/backpocket/releases/tag/v1.1.0"
		u["available"] = offer
		u["reason"] = "this update changes the launcher: install it with Backpocket Setup"
	}
	return map[string]any{"version": "1.0.0", "commit": "4f2c9e1", "channel": f.channel, "auto_install": f.auto,
		"model": "MU5250", "firmware": "BD_STDPLMU5250V1.0.0B02", "uptime_s": int64(t.Sub(f.started) / time.Second),
		"router_uptime_s": int64(t.Sub(f.started)/time.Second) + 412, "hook": "installed", "update": u}
}

// handler serves the page from disk and the fake API, with the real API's
// rules: the X-Backpocket header on writes, the session cookie on the rest.
func (f *fake) handler(pagePath string, logger *log.Logger) http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		b, err := os.ReadFile(pagePath)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if h := scriptHash(b); h != "" && !bytes.Contains(b, []byte(h)) {
			logger.Printf("the page's CSP does not allow its script: put script-src '%s' in the meta tag (go test ./internal/daemon says so too)", h)
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(b)
	})
	// The strings sit next to the page, as in the daemon: web/i18n/<lang>.json, read on every request.
	mux.HandleFunc("GET /i18n/{file}", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("file")
		b, err := os.ReadFile(filepath.Join(filepath.Dir(pagePath), "web", "i18n", name))
		if err != nil || !langFile.MatchString(name) {
			writeError(w, http.StatusNotFound, "not_found", "not found")
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(b)
	})
	mux.HandleFunc("GET /dev/update", func(w http.ResponseWriter, r *http.Request) {
		pct := -1
		if p := r.URL.Query().Get("percent"); p != "" {
			pct, _ = strconv.Atoi(p)
		}
		f.mu.Lock()
		err := f.setUpdate(r.URL.Query().Get("state"), pct)
		f.mu.Unlock()
		if err != nil {
			writeError(w, http.StatusBadRequest, "bad_request", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	mux.HandleFunc("GET /dev/limits", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.limits = map[string]any{"state": r.URL.Query().Get("state"), "accelerator": false}
		if reason := r.URL.Query().Get("reason"); reason != "" {
			f.limits["reason"] = reason
		}
		f.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	mux.HandleFunc("POST /api/v1/login", f.write(false, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Password string `json:"password"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil || req.Password == "" {
			writeError(w, http.StatusBadRequest, "password_required", "password required")
			return
		}
		if !f.checkPassword(w, req.Password) {
			return
		}
		token := randomHex(16)
		f.sessions[token] = true
		http.SetCookie(w, &http.Cookie{Name: "backpocket_session", Value: token, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode})
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("POST /api/v1/logout", f.write(false, func(w http.ResponseWriter, r *http.Request) {
		if c, err := r.Cookie("backpocket_session"); err == nil {
			delete(f.sessions, c.Value)
		}
		http.SetCookie(w, &http.Cookie{Name: "backpocket_session", Value: "", Path: "/", MaxAge: -1})
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("GET /api/v1/status", f.read(func(w http.ResponseWriter, _ *http.Request) {
		f.step()
		writeJSON(w, http.StatusOK, f.status())
	}))
	mux.HandleFunc("POST /api/v1/tunnel", f.write(true, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Enabled *bool  `json:"enabled"`
			Profile string `json:"profile"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil || req.Enabled == nil {
			writeError(w, http.StatusBadRequest, "bad_request", `body must be {"enabled": true|false}`)
			return
		}
		next := f.active
		if req.Profile != "" {
			if f.find(req.Profile) == nil {
				writeError(w, http.StatusNotFound, "not_found", "profile not found")
				return
			}
			next = req.Profile
		}
		if *req.Enabled && next == "" {
			writeError(w, http.StatusConflict, "no_profile", "no profile selected: pick one first")
			return
		}
		f.enabled, f.active = *req.Enabled, next
		for _, p := range f.profiles {
			p.Active = p.ID == next
		}
		writeJSON(w, http.StatusOK, f.status())
	}))
	mux.HandleFunc("GET /api/v1/profiles", f.read(func(w http.ResponseWriter, _ *http.Request) {
		for _, p := range f.profiles {
			p.Active = p.ID == f.active
		}
		writeJSON(w, http.StatusOK, map[string]any{"profiles": f.profiles})
	}))
	mux.HandleFunc("POST /api/v1/profiles", f.write(true, f.createProfile))
	mux.HandleFunc("PATCH /api/v1/profiles/{id}", f.write(true, func(w http.ResponseWriter, r *http.Request) {
		p := f.find(r.PathValue("id"))
		var req struct {
			Name string `json:"name"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch name := strings.TrimSpace(req.Name); {
		case p == nil:
			writeError(w, http.StatusNotFound, "not_found", "profile not found")
		case name == "":
			writeError(w, http.StatusBadRequest, "name_required", "name required")
		case len([]rune(name)) > 40:
			writeError(w, http.StatusBadRequest, "name_too_long", "name too long")
		case f.taken(name, p.ID):
			writeError(w, http.StatusConflict, "name_taken", "name taken")
		default:
			p.Name = name
			writeJSON(w, http.StatusOK, p)
		}
	}))
	mux.HandleFunc("DELETE /api/v1/profiles/{id}", f.write(true, func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		switch {
		case f.find(id) == nil:
			writeError(w, http.StatusNotFound, "not_found", "profile not found")
		case id == f.active && f.enabled:
			writeError(w, http.StatusConflict, "active_profile", "the profile is in use")
		default:
			f.profiles = slices.DeleteFunc(f.profiles, func(p *profile) bool { return p.ID == id })
			if id == f.active {
				f.active = ""
			}
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	mux.HandleFunc("GET /api/v1/clients", f.read(func(w http.ResponseWriter, _ *http.Request) {
		f.step()
		list := make([]client, len(f.clients))
		for i, c := range f.clients {
			list[i] = *c
			list[i].Self = c.MAC == f.ownMAC // the page is "used from" the iPhone
		}
		writeJSON(w, http.StatusOK, map[string]any{"interval_s": 2, "limits": f.limits, "clients": list})
	}))
	mux.HandleFunc("POST /api/v1/clients/reset", f.write(true, func(w http.ResponseWriter, r *http.Request) {
		c := f.client(w, r, nil)
		if c == nil {
			return
		}
		c.Today, c.Month, c.Since = amount{}, amount{}, f.now().UTC().Format(time.RFC3339)
		writeJSON(w, http.StatusOK, c)
	}))
	mux.HandleFunc("POST /api/v1/clients/limit", f.write(true, func(w http.ResponseWriter, r *http.Request) {
		var l struct {
			Down *int `json:"down_kbps"`
			Up   *int `json:"up_kbps"`
		}
		c := f.client(w, r, &l)
		if c == nil {
			return
		}
		if l.Down == nil || l.Up == nil {
			writeError(w, http.StatusBadRequest, "bad_request", `body must be {"mac": "…", "down_kbps": N, "up_kbps": N}`)
			return
		}
		floor := 100
		if c.MAC == f.ownMAC {
			floor = 500
		}
		in := func(k int) bool { return k == 0 || k >= floor && k <= 1000000 }
		if !in(*l.Down) || !in(*l.Up) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "limit out of range", "code": "limit_out_of_range", "min_kbps": floor, "max_kbps": 1000000})
			return
		}
		c.Limit = &limit{DownKbps: *l.Down, UpKbps: *l.Up}
		if *l.Down == 0 && *l.Up == 0 {
			c.Limit = nil
		}
		writeJSON(w, http.StatusOK, c)
	}))
	mux.HandleFunc("GET /api/v1/system", f.read(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, f.system())
	}))
	mux.HandleFunc("POST /api/v1/system/update/check", f.write(true, func(w http.ResponseWriter, _ *http.Request) {
		if f.update == "downloading" || f.update == "installing" {
			writeError(w, http.StatusConflict, "busy", "an update is running")
			return
		}
		_ = f.setUpdate("checking", -1)
		writeJSON(w, http.StatusAccepted, f.system())
	}))
	mux.HandleFunc("POST /api/v1/system/update/install", f.write(true, func(w http.ResponseWriter, _ *http.Request) {
		switch f.update {
		case "available", "failed":
			_ = f.setUpdate("downloading", -1)
			writeJSON(w, http.StatusAccepted, f.system())
		case "needs_setup":
			writeError(w, http.StatusConflict, "needs_setup", "only Backpocket Setup installs this update")
		case "downloading", "installing", "checking":
			writeError(w, http.StatusConflict, "busy", "an update is running")
		default:
			writeError(w, http.StatusConflict, "no_update", "no update on offer")
		}
	}))
	mux.HandleFunc("PUT /api/v1/system/settings", f.write(true, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Channel *string `json:"channel"`
			Auto    *bool   `json:"auto_install"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil || req.Channel == nil && req.Auto == nil ||
			req.Channel != nil && *req.Channel != "stable" && *req.Channel != "beta" {
			writeError(w, http.StatusBadRequest, "bad_request", "bad settings")
			return
		}
		if req.Channel != nil && *req.Channel != f.channel {
			f.channel = *req.Channel
			_ = f.setUpdate("idle", -1)
		}
		if req.Auto != nil {
			f.auto = *req.Auto
		}
		writeJSON(w, http.StatusOK, f.system())
	}))
	mux.HandleFunc("POST /api/v1/system/uninstall", f.write(true, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Password string `json:"password"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil || req.Password == "" {
			writeError(w, http.StatusBadRequest, "password_required", "password required")
			return
		}
		if !f.checkPassword(w, req.Password) {
			return
		}
		answer := map[string]bool{"ok": true}
		if f.hookLeft {
			answer["hook_left"] = true
		}
		writeJSON(w, http.StatusAccepted, answer)
	}))
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotFound, "not_found", "not found")
	})
	return mux
}

// read needs the session; write also needs X-Backpocket (and the session
// unless it is login or logout). Both hold f.mu.
func (f *fake) read(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if !f.authed(w, r) {
			return
		}
		h(w, r)
	}
}

func (f *fake) write(session bool, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Backpocket") != "1" {
			writeError(w, http.StatusForbidden, "missing_header", "missing X-Backpocket header")
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if session && !f.authed(w, r) {
			return
		}
		h(w, r)
	}
}

func (f *fake) authed(w http.ResponseWriter, r *http.Request) bool {
	if c, err := r.Cookie("backpocket_session"); err == nil && f.sessions[c.Value] {
		return true
	}
	writeError(w, http.StatusUnauthorized, "login_required", "login required")
	return false
}

// checkPassword behaves like the router's login: 5 wrong tries lock it for 5 minutes.
func (f *fake) checkPassword(w http.ResponseWriter, pw string) bool {
	if left := f.lockedTil.Sub(f.now()); left > 0 {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "locked", "code": "locked", "retry_after_s": int(left.Seconds()) + 1})
		return false
	}
	if pw != f.password {
		f.wrong++
		if f.wrong >= 5 {
			f.wrong, f.lockedTil = 0, f.now().Add(5*time.Minute)
		}
		f.mu.Unlock()
		time.Sleep(time.Second)
		f.mu.Lock()
		writeError(w, http.StatusUnauthorized, "wrong_password", "wrong password")
		return false
	}
	f.wrong = 0
	return true
}

func (f *fake) taken(name, except string) bool {
	for _, p := range f.profiles {
		if p.ID != except && strings.EqualFold(p.Name, name) {
			return true
		}
	}
	return false
}

// client decodes {"mac": …} (and more into extra) and finds the device.
func (f *fake) client(w http.ResponseWriter, r *http.Request, extra any) *client {
	b, _ := io.ReadAll(http.MaxBytesReader(w, r.Body, 1024))
	var req struct {
		MAC string `json:"mac"`
	}
	if json.Unmarshal(b, &req) != nil || extra != nil && json.Unmarshal(b, extra) != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "not JSON")
		return nil
	}
	mac := strings.ToUpper(strings.ReplaceAll(req.MAC, "-", ":"))
	for _, c := range f.clients {
		if c.MAC == mac {
			return c
		}
	}
	writeError(w, http.StatusNotFound, "not_found", "client not found")
	return nil
}

// createProfile reads the name and one source and checks them roughly like
// the router; a QR photo always reads as a made-up "Parents" profile.
func (f *fake) createProfile(w http.ResponseWriter, r *http.Request) {
	dry := r.URL.Query().Get("dry_run") == "1"
	if err := r.ParseMultipartForm(11 << 20); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "not a form")
		return
	}
	name := strings.TrimSpace(r.FormValue("name"))
	switch {
	case len(f.profiles) >= 20:
		writeError(w, http.StatusConflict, "limit_reached", "20 profiles at most")
		return
	case name == "" && !dry:
		writeError(w, http.StatusBadRequest, "name_required", "name required")
		return
	case len([]rune(name)) > 40:
		writeError(w, http.StatusBadRequest, "name_too_long", "name too long")
		return
	case name != "" && f.taken(name, ""):
		writeError(w, http.StatusConflict, "name_taken", "name taken")
		return
	}
	config := r.FormValue("config")
	if file, _, err := r.FormFile("file"); err == nil {
		b, _ := io.ReadAll(file)
		_ = file.Close()
		config = string(b)
	}
	if file, _, err := r.FormFile("qr"); err == nil {
		_ = file.Close()
		config = "[Interface]\nAddress = 10.7.7.3/32\nDNS = 10.7.7.1\n[Peer]\nEndpoint = cottage.example.net:51820\nAllowedIPs = 0.0.0.0/0\n"
	}
	s, code := parseConfig(config)
	if code != "" {
		writeError(w, http.StatusBadRequest, code, code)
		return
	}
	p := &profile{Name: name, Created: f.now().UTC().Format(time.RFC3339), Summary: s}
	if !dry {
		p.ID = strings.ToLower(randomHex(4))
		f.profiles = append(f.profiles, p)
	}
	writeJSON(w, http.StatusCreated, p)
}

func parseConfig(text string) (*summary, string) {
	if !strings.Contains(text, "[Interface]") {
		if strings.TrimSpace(text) == "" {
			return nil, "missing_field"
		}
		return nil, "invalid_config"
	}
	if strings.Count(text, "[Peer]") > 1 {
		return nil, "too_many_peers"
	}
	s := &summary{PeerKey: "bG9yZW0gaXBzdW0gZG9sb3Igc2l0IGFtZXQgZmFrZT0=", Allowed: []string{"0.0.0.0/0"}}
	for _, line := range strings.Split(text, "\n") {
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		v = strings.TrimSpace(strings.Split(v, ",")[0])
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "address":
			s.Address = v
		case "dns":
			s.DNS = v
		case "endpoint":
			s.Endpoint = v
		case "allowedips":
			s.Allowed = []string{v}
		}
	}
	if s.Address == "" || s.Endpoint == "" {
		return nil, "missing_field"
	}
	s.Full = slices.Contains(s.Allowed, "0.0.0.0/0")
	return s, ""
}

// scriptHash is the CSP hash of the page's inline script, "" without one.
func scriptHash(page []byte) string {
	start := bytes.Index(page, []byte("<script>"))
	end := bytes.LastIndex(page, []byte("</script>"))
	if start < 0 || end < start {
		return ""
	}
	sum := sha256.Sum256(page[start+len("<script>") : end])
	return "sha256-" + base64.StdEncoding.EncodeToString(sum[:])
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]string{"error": msg, "code": code})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// MarshalJSON sends whole bytes, as the router does.
func (a amount) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Down int64 `json:"down"`
		Up   int64 `json:"up"`
	}{int64(a.Down), int64(a.Up)})
}
