package daemon

import (
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"

	"github.com/devXpro/backpocket/internal/auth"
	"github.com/devXpro/backpocket/internal/profiles"
	"github.com/devXpro/backpocket/internal/tunnel"
)

// sys fakes the router: it records commands and tracks whether wg0 and the rules exist.
type sys struct {
	calls     []string
	link      bool
	rules     bool
	handshake time.Time
	configs   int
	addr      string         // wg0's address
	dev       wgtypes.Device // keys and peer as configured
}

func (s *sys) Run(name string, args ...string) (string, error) {
	line := name + " " + strings.Join(args, " ")
	switch {
	case strings.Contains(line, " -S HOMENET"), strings.Contains(line, " -C "), strings.Contains(line, " -D "):
		return "", errors.New("missing")
	case strings.Contains(line, " -S "):
		return "", nil
	case line == "ip rule show":
		if s.rules {
			return "90:\tfrom all iif br-lan lookup 100\n91:\tfrom all iif br-lan unreachable", nil
		}
		return "0:\tfrom all lookup local", nil
	case strings.HasPrefix(line, "ip link show"):
		if !s.link {
			return "", errors.New("no link")
		}
	case strings.HasPrefix(line, "ip link add"):
		s.link = true
	case strings.HasPrefix(line, "ip link del"):
		s.link, s.addr = false, ""
	case strings.HasPrefix(line, "ip address replace "):
		s.addr = args[2]
	case line == "ip -o -4 addr show dev wg0" && s.addr != "":
		s.calls = append(s.calls, line)
		return "7: wg0    inet " + s.addr + " scope global wg0", nil
	case strings.HasPrefix(line, "ip rule add"):
		s.rules = true
	case strings.HasPrefix(line, "ip rule del"):
		if !s.rules {
			return "", errors.New("no rule")
		}
		s.rules = false
	}
	s.calls = append(s.calls, line)
	return "", nil
}

func (s *sys) ConfigureDevice(_ string, c wgtypes.Config) error {
	s.configs++
	if c.PrivateKey != nil {
		s.dev.PublicKey = c.PrivateKey.PublicKey()
	}
	if c.ReplacePeers {
		s.dev.Peers = []wgtypes.Peer{{PublicKey: c.Peers[0].PublicKey}}
		if c.Peers[0].PresharedKey != nil {
			s.dev.Peers[0].PresharedKey = *c.Peers[0].PresharedKey
		}
	}
	return nil
}

func (s *sys) Device(string) (*wgtypes.Device, error) {
	if !s.link {
		return nil, errors.New("no device")
	}
	d := s.dev
	d.Peers = []wgtypes.Peer{{
		Endpoint:          &net.UDPAddr{IP: net.IPv4(203, 0, 113, 1), Port: 51820},
		LastHandshakeTime: s.handshake,
	}}
	if len(s.dev.Peers) == 1 {
		d.Peers[0].PublicKey, d.Peers[0].PresharedKey = s.dev.Peers[0].PublicKey, s.dev.Peers[0].PresharedKey
	}
	return &d, nil
}

var now = time.Date(2026, 12, 3, 15, 0, 0, 0, time.UTC)

func newDaemon(t *testing.T) (*Daemon, *sys) {
	t.Helper()
	dir := t.TempDir()
	priv, _ := wgtypes.GeneratePrivateKey()
	peer, _ := wgtypes.GeneratePrivateKey()
	conf := fmt.Sprintf("[Interface]\nPrivateKey=%s\nAddress=10.5.5.7/32\nDNS=10.5.5.1\n[Peer]\nPublicKey=%s\nAllowedIPs=0.0.0.0/0\nEndpoint=home.example.net:51820\n", priv, peer.PublicKey())
	if err := os.WriteFile(filepath.Join(dir, "profile.conf"), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	s := &sys{}
	d := &Daemon{
		Cfg: tunnel.Default(), ProfilePath: filepath.Join(dir, "profile.conf"), StatePath: filepath.Join(dir, "state.json"),
		Runner: s, Dev: s, Now: func() time.Time { return now }, Stale: 3 * time.Minute,
		Resolve: func(string) (*net.UDPAddr, error) { return &net.UDPAddr{IP: net.IPv4(203, 0, 113, 1), Port: 51820}, nil },
		Log:     log.New(io.Discard, "", 0),
		Profiles: &profiles.Store{Dir: filepath.Join(dir, "profiles"), MetaPath: filepath.Join(dir, "profiles.json"),
			Now: func() time.Time { return now }},
	}
	if err := d.Load(); err != nil { // imports profile.conf as the active "Home"
		t.Fatal(err)
	}
	return d, s
}

func TestSwitchOnPersistsAndBringsUp(t *testing.T) {
	d, s := newDaemon(t)
	if err := d.SetTunnel(true, ""); err != nil {
		t.Fatal(err)
	}
	if !s.link || !s.rules || s.configs != 1 {
		t.Fatalf("link=%v rules=%v configs=%d", s.link, s.rules, s.configs)
	}
	d2, _ := newDaemon(t)
	d2.StatePath = d.StatePath
	if err := d2.Load(); err != nil || !d2.Status().Enabled {
		t.Fatalf("state not persisted: %v", err)
	}
}

func TestTickRepairsWithoutTouchingThePeer(t *testing.T) {
	d, s := newDaemon(t)
	if err := d.SetTunnel(true, ""); err != nil {
		t.Fatal(err)
	}
	s.handshake = now.Add(-30 * time.Second)
	s.rules = false // the stock firewall or someone removed our rules
	d.Tick()
	if !s.rules {
		t.Error("rules not restored")
	}
	if s.configs != 1 {
		t.Errorf("peer reconfigured %d times; a fresh handshake must not be reset", s.configs)
	}
	if got := d.Status().State; got != "connected" {
		t.Errorf("state = %s", got)
	}
}

func TestTickRebuildsMissingLink(t *testing.T) {
	d, s := newDaemon(t)
	if err := d.SetTunnel(true, ""); err != nil {
		t.Fatal(err)
	}
	s.link = false
	d.Tick()
	if !s.link || s.configs != 2 {
		t.Errorf("link=%v configs=%d", s.link, s.configs)
	}
	if got := d.Status().State; got != "connecting" {
		t.Errorf("without a handshake the state must be connecting, got %s", got)
	}
}

// Review 2, finding 1: Start says whether the apply worked, so the applied
// marker is written only after one that did.
func TestStartReportsAFailedApply(t *testing.T) {
	d, _ := newDaemon(t)
	if err := d.SetTunnel(true, ""); err != nil {
		t.Fatal(err)
	}
	resolve := d.Resolve
	d.Resolve = func(string) (*net.UDPAddr, error) { return nil, errors.New("no such host") }
	if err := d.Start(); err == nil {
		t.Error("an apply whose endpoint does not resolve must fail")
	}
	d.Resolve = resolve
	if err := d.Start(); err != nil {
		t.Errorf("a working apply: %v", err)
	}
}

func TestSwitchOffTearsDown(t *testing.T) {
	d, s := newDaemon(t)
	_ = d.SetTunnel(true, "")
	if err := d.SetTunnel(false, ""); err != nil {
		t.Fatal(err)
	}
	if s.link || s.rules {
		t.Errorf("link=%v rules=%v after off", s.link, s.rules)
	}
	if d.Status().State != "off" {
		t.Error("state must be off")
	}
}

func TestHandlerGuards(t *testing.T) {
	d, s := newDaemon(t)
	h := d.Handler("192.168.0.1:9191")
	do := func(method, host, body string, hdr bool) int {
		req := httptest.NewRequest(method, "http://"+host+"/api/v1/tunnel", strings.NewReader(body))
		if hdr {
			req.Header.Set("X-Backpocket", "1")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	if c := do(http.MethodPost, "evil.example:9191", `{"enabled":true}`, true); c != http.StatusMisdirectedRequest {
		t.Errorf("foreign Host: %d", c)
	}
	if c := do(http.MethodPost, "192.168.0.1:9191", `{"enabled":true}`, false); c != http.StatusForbidden {
		t.Errorf("no X-Backpocket: %d", c)
	}
	if c := do(http.MethodPost, "192.168.0.1:9191", `{}`, true); c != http.StatusBadRequest {
		t.Errorf("empty body: %d", c)
	}
	if s.link {
		t.Fatal("a rejected request changed the router")
	}
	if c := do(http.MethodPost, "192.168.0.1:9191", `{"enabled":true}`, true); c != http.StatusOK || !s.link {
		t.Errorf("valid request: %d link=%v", c, s.link)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://192.168.0.1:9191/", nil))
	page := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(page, "<title>Backpocket</title>") || !strings.Contains(page, ">VPN<") ||
		!strings.Contains(page, ">Devices<") || !strings.Contains(page, `fetch("/api/v1/clients"`) {
		t.Errorf("page: %d", rec.Code)
	}
	if strings.Contains(page, `src="http`) || strings.Contains(page, `href="http`) || strings.Contains(page, "url(http") {
		t.Error("the page loads an external resource")
	}
}

type fakeVerifier struct{ locked bool }

func (f fakeVerifier) Verify(pw string) error {
	switch {
	case f.locked:
		return auth.ErrLocked{Seconds: 120}
	case pw == "s3cret":
		return nil
	}
	return auth.ErrWrongPassword
}

func TestLoginFlow(t *testing.T) {
	d, s := newDaemon(t)
	d.Sessions = &auth.Sessions{Path: filepath.Join(t.TempDir(), "sessions.json"), TTL: time.Hour, Now: func() time.Time { return now }}
	if err := d.Sessions.Load(); err != nil {
		t.Fatal(err)
	}
	d.Verifier = fakeVerifier{}
	h := d.Handler()
	call := func(method, path, body string, cookie *http.Cookie) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("X-Backpocket", "1")
		if cookie != nil {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	if c := call(http.MethodGet, "/api/v1/status", "", nil).Code; c != http.StatusUnauthorized {
		t.Fatalf("status without login: %d", c)
	}
	if c := call(http.MethodPost, "/api/v1/tunnel", `{"enabled":true}`, nil).Code; c != http.StatusUnauthorized || s.link {
		t.Fatalf("tunnel without login: %d link=%v", c, s.link)
	}
	if c := call(http.MethodPost, "/api/v1/login", `{"password":"nope"}`, nil).Code; c != http.StatusUnauthorized {
		t.Fatalf("wrong password: %d", c)
	}
	rec := call(http.MethodPost, "/api/v1/login", `{"password":"s3cret"}`, nil)
	cookies := rec.Result().Cookies()
	if rec.Code != http.StatusOK || len(cookies) != 2 || !cookies[1].HttpOnly || cookies[1].SameSite != http.SameSiteStrictMode ||
		cookies[1].Name != "backpocket_session" {
		t.Fatalf("login: %d cookies=%v", rec.Code, cookies)
	}
	session := cookies[1]
	if c := call(http.MethodGet, "/api/v1/status", "", session).Code; c != http.StatusOK {
		t.Fatalf("status with session: %d", c)
	}
	if c := call(http.MethodPost, "/api/v1/tunnel", `{"enabled":true}`, session).Code; c != http.StatusOK || !s.link {
		t.Fatalf("tunnel with session: %d link=%v", c, s.link)
	}
	call(http.MethodPost, "/api/v1/logout", "", session)
	if c := call(http.MethodGet, "/api/v1/status", "", session).Code; c != http.StatusUnauthorized {
		t.Fatalf("status after logout: %d", c)
	}
	d.Verifier = fakeVerifier{locked: true}
	if c := call(http.MethodPost, "/api/v1/login", `{"password":"s3cret"}`, nil).Code; c != http.StatusTooManyRequests {
		t.Fatalf("locked login: %d", c)
	}
}

func TestStatusNeverLeaksKeys(t *testing.T) {
	d, _ := newDaemon(t)
	raw, _ := os.ReadFile(d.ProfilePath)
	priv := strings.TrimSpace(strings.Split(strings.Split(string(raw), "PrivateKey=")[1], "\n")[0])
	rec := httptest.NewRecorder()
	d.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/status", nil))
	if strings.Contains(rec.Body.String(), priv) {
		t.Fatal("status leaks the private key")
	}
}
