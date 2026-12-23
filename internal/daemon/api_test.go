package daemon

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/gif"
	"image/png"
	"io"
	"log"
	"math/rand/v2"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/makiuchi-d/gozxing"
	"github.com/makiuchi-d/gozxing/qrcode"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"

	"github.com/devXpro/backpocket/internal/auth"
	"github.com/devXpro/backpocket/internal/fakerouter"
	"github.com/devXpro/backpocket/internal/profiles"
	"github.com/devXpro/backpocket/internal/tunnel"
)

const host = "192.168.0.1:9191"

// env is a daemon on a fake router with a live session, recording every
// response body and log line so the leak test can scan them.
type env struct {
	t       *testing.T
	d       *Daemon
	r       *fakerouter.Router
	h       http.Handler
	cookie  *http.Cookie
	dir     string
	logs    *syncBuffer
	bodies  []string
	secrets []string // every private and preshared key handed to the daemon
	fail    map[string]bool
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func newEnv(t *testing.T) *env {
	t.Helper()
	dir := t.TempDir()
	e := &env{t: t, r: fakerouter.New(), dir: dir, logs: &syncBuffer{}, fail: map[string]bool{}}
	e.d = &Daemon{
		Cfg: tunnel.Default(), ProfilePath: filepath.Join(dir, "profile.conf"), StatePath: filepath.Join(dir, "state.json"),
		Profiles: &profiles.Store{Dir: filepath.Join(dir, "profiles"), MetaPath: filepath.Join(dir, "profiles.json"),
			Now: func() time.Time { return now }},
		Runner: e.r, Dev: e.r, Now: func() time.Time { return now }, Stale: 3 * time.Minute,
		Log:      log.New(e.logs, "", 0),
		Verifier: fakeVerifier{},
		Sessions: &auth.Sessions{TTL: time.Hour, Now: func() time.Time { return now }},
	}
	e.d.Resolve = func(endpoint string) (*net.UDPAddr, error) {
		if e.fail[endpoint] {
			return nil, errors.New("no such host")
		}
		return &net.UDPAddr{IP: net.IPv4(203, 0, 113, 7), Port: 51820}, nil
	}
	if err := e.d.Sessions.Load(); err != nil {
		t.Fatal(err)
	}
	if err := e.d.Load(); err != nil {
		t.Fatal(err)
	}
	token, err := e.d.Sessions.New()
	if err != nil {
		t.Fatal(err)
	}
	e.cookie = &http.Cookie{Name: sessionCookie, Value: token}
	e.h = e.d.Handler(host)
	return e
}

// conf returns a client config with fresh throwaway keys and remembers them.
func (e *env) conf(addr, dns, endpoint string) string {
	e.t.Helper()
	priv, err := wgtypes.GeneratePrivateKey()
	if err != nil {
		e.t.Fatal(err)
	}
	peer, err := wgtypes.GeneratePrivateKey()
	if err != nil {
		e.t.Fatal(err)
	}
	psk, err := wgtypes.GenerateKey()
	if err != nil {
		e.t.Fatal(err)
	}
	e.secrets = append(e.secrets, priv.String(), psk.String())
	c := fmt.Sprintf("[Interface]\nPrivateKey = %s\nAddress = %s\n", priv, addr)
	if dns != "" {
		c += "DNS = " + dns + "\n"
	}
	return c + fmt.Sprintf("\n[Peer]\nPublicKey = %s\nPresharedKey = %s\nAllowedIPs = 0.0.0.0/0\nEndpoint = %s\n", peer.PublicKey(), psk, endpoint)
}

type req struct {
	method, path string
	body         io.Reader
	ctype        string
	noCookie     bool
	noCSRF       bool
	header       string // the CSRF header's name; "" is X-Backpocket
	host         string
}

func (e *env) do(q req) *httptest.ResponseRecorder {
	e.t.Helper()
	if q.host == "" {
		q.host = host
	}
	r := httptest.NewRequest(q.method, "http://"+q.host+q.path, q.body)
	if q.ctype != "" {
		r.Header.Set("Content-Type", q.ctype)
	}
	if !q.noCSRF {
		name := q.header
		if name == "" {
			name = "X-Backpocket"
		}
		r.Header.Set(name, "1")
	}
	if !q.noCookie {
		r.AddCookie(e.cookie)
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, r)
	e.bodies = append(e.bodies, rec.Body.String())
	return rec
}

func (e *env) json(method, path string, v any) *httptest.ResponseRecorder {
	e.t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		e.t.Fatal(err)
	}
	return e.do(req{method: method, path: path, body: bytes.NewReader(b), ctype: "application/json"})
}

// form posts a multipart form; files maps a field to its file content.
func (e *env) form(path string, fields map[string]string, files map[string][]byte) *httptest.ResponseRecorder {
	e.t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for k, v := range fields {
		if err := mw.WriteField(k, v); err != nil {
			e.t.Fatal(err)
		}
	}
	for k, v := range files {
		fw, err := mw.CreateFormFile(k, k+".bin")
		if err != nil {
			e.t.Fatal(err)
		}
		if _, err := fw.Write(v); err != nil {
			e.t.Fatal(err)
		}
	}
	if err := mw.Close(); err != nil {
		e.t.Fatal(err)
	}
	return e.do(req{method: http.MethodPost, path: path, body: &buf, ctype: mw.FormDataContentType()})
}

// add stores a profile through the API and returns it.
func (e *env) add(name, config string) Profile {
	e.t.Helper()
	rec := e.json(http.MethodPost, "/api/v1/profiles", map[string]string{"name": name, "config": config})
	if rec.Code != http.StatusCreated {
		e.t.Fatalf("add %s: %d %s", name, rec.Code, rec.Body)
	}
	var p Profile
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		e.t.Fatal(err)
	}
	return p
}

func (e *env) status() View {
	e.t.Helper()
	rec := e.do(req{method: http.MethodGet, path: "/api/v1/status"})
	var v View
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &v) != nil {
		e.t.Fatalf("status: %d %s", rec.Code, rec.Body)
	}
	return v
}

func (e *env) list() []Profile {
	e.t.Helper()
	rec := e.do(req{method: http.MethodGet, path: "/api/v1/profiles"})
	var out struct{ Profiles []Profile }
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
		e.t.Fatalf("list: %d %s", rec.Code, rec.Body)
	}
	return out.Profiles
}

func wantError(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	var body apiError
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != status || body.Code != code || body.Error == "" {
		t.Errorf("got %d %s, want %d with code %q", rec.Code, strings.TrimSpace(rec.Body.String()), status, code)
	}
}

func qrPNG(t *testing.T, text string) []byte {
	t.Helper()
	m, err := qrcode.NewQRCodeWriter().Encode(text, gozxing.BarcodeFormat_QR_CODE, 400, 400, nil)
	if err != nil {
		t.Fatal(err)
	}
	img := image.NewGray(image.Rect(0, 0, m.GetWidth(), m.GetHeight()))
	for y := range m.GetHeight() {
		for x := range m.GetWidth() {
			if !m.Get(x, y) {
				img.Pix[y*img.Stride+x] = 255
			}
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestMigrationImportsTheLegacyProfileOnce(t *testing.T) {
	dir := t.TempDir()
	legacy := filepath.Join(dir, "profile.conf")
	probe := &env{t: t}
	conf := probe.conf("10.5.5.7/32", "10.5.5.1", "home.example.net:51820")
	if err := os.WriteFile(legacy, []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte(`{"enabled": true}`+"\n"), 0o600); err != nil { // the old format
		t.Fatal(err)
	}
	load := func() *Daemon {
		d := &Daemon{ProfilePath: legacy, StatePath: filepath.Join(dir, "state.json"), Log: log.New(io.Discard, "", 0),
			Profiles: &profiles.Store{Dir: filepath.Join(dir, "profiles"), MetaPath: filepath.Join(dir, "profiles.json"), Now: time.Now}}
		if err := d.Load(); err != nil {
			t.Fatal(err)
		}
		return d
	}
	d := load()
	list := d.Profiles.List()
	if len(list) != 1 || list[0].Name != "Home" || d.profile != list[0].ID || !d.enabled {
		t.Fatalf("after import: %+v active=%q enabled=%v", list, d.profile, d.enabled)
	}
	var st persisted
	raw, _ := os.ReadFile(filepath.Join(dir, "state.json"))
	if err := json.Unmarshal(raw, &st); err != nil || !st.Enabled || st.Profile != list[0].ID {
		t.Fatalf("state.json = %s", raw)
	}
	if b, err := os.ReadFile(legacy); err != nil || string(b) != conf {
		t.Fatal("the legacy file must stay untouched for the old binary")
	}
	if d2 := load(); len(d2.Profiles.List()) != 1 || d2.profile != list[0].ID {
		t.Fatalf("second start imported again: %+v", d2.Profiles.List())
	}
	// Deleting every profile must not bring "Home" back at the next start.
	if err := d.Profiles.Delete(list[0].ID); err != nil {
		t.Fatal(err)
	}
	if d3 := load(); len(d3.Profiles.List()) != 0 || d3.profile != "" {
		t.Fatalf("deleted profile came back: %+v", d3.Profiles.List())
	}
}

func TestMigrationRepeatsAfterACrashBeforeTheStore(t *testing.T) {
	dir := t.TempDir()
	probe := &env{t: t}
	if err := os.WriteFile(filepath.Join(dir, "profile.conf"), []byte(probe.conf("10.5.5.7/32", "", "h.example.net:1")), 0o600); err != nil {
		t.Fatal(err)
	}
	// The state was saved with the new id, then the process died.
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte(`{"enabled":true,"profile":"aaaaaaaa"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	d := &Daemon{ProfilePath: filepath.Join(dir, "profile.conf"), StatePath: filepath.Join(dir, "state.json"), Log: log.New(io.Discard, "", 0),
		Profiles: &profiles.Store{Dir: filepath.Join(dir, "profiles"), MetaPath: filepath.Join(dir, "profiles.json"), Now: time.Now}}
	if err := d.Load(); err != nil {
		t.Fatal(err)
	}
	if m, ok := d.Profiles.Get(d.profile); !ok || m.Name != "Home" {
		t.Fatalf("active profile %q not imported", d.profile)
	}
}

func TestBrokenLegacyProfileHoldsTraffic(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "profile.conf"), []byte("[Interface]\nPrivateKey = nope\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte(`{"enabled":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	r := fakerouter.New()
	d := &Daemon{Cfg: tunnel.Default(), ProfilePath: filepath.Join(dir, "profile.conf"), StatePath: filepath.Join(dir, "state.json"),
		Runner: r, Dev: r, Now: time.Now, Stale: time.Minute, Log: log.New(io.Discard, "", 0),
		Profiles: &profiles.Store{Dir: filepath.Join(dir, "profiles"), MetaPath: filepath.Join(dir, "profiles.json"), Now: time.Now}}
	if err := d.Load(); err != nil {
		t.Fatal(err)
	}
	if d.Profiles.Initialized() {
		t.Fatal("a broken legacy profile must not be imported")
	}
	d.Run(time.Hour, closed())
	v := d.Status()
	if !r.KillSwitch() || !r.KillSwitch6() || r.Steering() || !r.Hooked("ip6tables", "filter", "FORWARD", "HOMENET6_FWD") || v.LastError == "" || v.State != "connecting" {
		t.Errorf("on without a profile must hold LAN traffic: kill=%v steering=%v err=%q state=%s", r.KillSwitch(), r.Steering(), v.LastError, v.State)
	}
}

func closed() chan struct{} {
	c := make(chan struct{})
	close(c)
	return c
}

// The boot script greps state.json and the old binary reads it: both must
// keep working with the new key.
func TestStateFileStaysCompatible(t *testing.T) {
	e := newEnv(t)
	p := e.add("Home", e.conf("10.5.5.7/32", "10.5.5.1", "h.example.net:51820"))
	grep := regexp.MustCompile(`"enabled": *true`) // deploy/start.sh
	for _, on := range []bool{true, false} {
		if rec := e.json(http.MethodPost, "/api/v1/tunnel", map[string]any{"enabled": on, "profile": p.ID}); rec.Code != http.StatusOK {
			t.Fatalf("tunnel %v: %d %s", on, rec.Code, rec.Body)
		}
		raw, err := os.ReadFile(e.d.StatePath)
		if err != nil {
			t.Fatal(err)
		}
		var old struct {
			Enabled bool `json:"enabled"`
		}
		if err := json.Unmarshal(raw, &old); err != nil || old.Enabled != on {
			t.Errorf("old binary reads %s as %v (%v)", raw, old.Enabled, err)
		}
		if grep.Match(raw) != on {
			t.Errorf("start.sh grep on %s: %v, want %v", raw, !on, on)
		}
		if st, err := os.Stat(e.d.StatePath); err != nil || st.Mode().Perm() != 0o600 {
			t.Errorf("state.json mode: %v", err)
		}
	}
}

// Pocket Router 1.0.6 sends X-Homenet and reads the homenet_session cookie
// from the login's Set-Cookie (URLSession joins several Set-Cookie headers
// with ", "); the page and newer clients use X-Backpocket and
// backpocket_session. Both names must work, in any mix.
func TestOldAndNewWireNamesBothWork(t *testing.T) {
	e := newEnv(t)
	call := func(method, path, body, header string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://"+host+path, strings.NewReader(body))
		if header != "" {
			r.Header.Set(header, "1")
		}
		for _, c := range cookies {
			r.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		e.h.ServeHTTP(rec, r)
		return rec
	}
	rec := call(http.MethodPost, "/api/v1/login", `{"password":"s3cret"}`, "X-Homenet")
	set := rec.Result().Header.Values("Set-Cookie")
	if rec.Code != http.StatusOK || len(set) != 2 {
		t.Fatalf("login with the old header: %d, Set-Cookie %q", rec.Code, set)
	}
	// What app 1.0.6 sees: one joined header, and it takes the first homenet_session.
	joined := strings.Join(set, ", ")
	name, rest, _ := strings.Cut(joined, "=")
	token, _, _ := strings.Cut(rest, ";")
	if name != "homenet_session" || token == "" {
		t.Fatalf("the joined Set-Cookie must start with homenet_session: %q", joined)
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 2 || cookies[0].Name != "homenet_session" || cookies[1].Name != "backpocket_session" ||
		cookies[0].Value != token || cookies[1].Value != token {
		t.Fatalf("login cookies: %v", cookies)
	}
	for _, c := range cookies {
		if !c.HttpOnly || c.SameSite != http.SameSiteStrictMode || c.Path != "/" || c.MaxAge != 3600 {
			t.Errorf("cookie %s: %+v", c.Name, c)
		}
	}
	oldC, newC := &http.Cookie{Name: "homenet_session", Value: token}, &http.Cookie{Name: "backpocket_session", Value: token}
	for _, header := range []string{"X-Homenet", "X-Backpocket"} {
		for _, c := range []*http.Cookie{oldC, newC} {
			if rec := call(http.MethodGet, "/api/v1/status", "", header, c); rec.Code != http.StatusOK {
				t.Errorf("status with %s and %s: %d", header, c.Name, rec.Code)
			}
			if rec := call(http.MethodPost, "/api/v1/tunnel", `{"enabled":false}`, header, c); rec.Code != http.StatusOK {
				t.Errorf("tunnel with %s and %s: %d %s", header, c.Name, rec.Code, rec.Body)
			}
		}
	}
	wantError(t, call(http.MethodPost, "/api/v1/tunnel", `{"enabled":false}`, "X-Other", newC), http.StatusForbidden, "missing_header")
	wantError(t, call(http.MethodGet, "/api/v1/status", "", "X-Backpocket", &http.Cookie{Name: "other_session", Value: token}),
		http.StatusUnauthorized, "login_required")

	// Logout with the old names ends the session under both and clears both cookies.
	rec = call(http.MethodPost, "/api/v1/logout", "", "X-Homenet", oldC)
	if rec.Code != http.StatusOK {
		t.Fatalf("logout: %d", rec.Code)
	}
	cleared := map[string]bool{}
	for _, c := range rec.Result().Cookies() {
		cleared[c.Name] = c.MaxAge < 0 && c.Value == ""
	}
	if !cleared["homenet_session"] || !cleared["backpocket_session"] {
		t.Errorf("logout must clear both cookies: %q", rec.Result().Header.Values("Set-Cookie"))
	}
	for _, c := range []*http.Cookie{oldC, newC} {
		wantError(t, call(http.MethodGet, "/api/v1/status", "", "X-Backpocket", c), http.StatusUnauthorized, "login_required")
	}
}

func TestEndpointsNeedSessionHeaderAndHost(t *testing.T) {
	e := newEnv(t)
	p := e.add("Home", e.conf("10.5.5.7/32", "10.5.5.1", "h.example.net:51820"))
	routes := []struct {
		method, path string
		change       bool
	}{
		{http.MethodGet, "/api/v1/profiles", false},
		{http.MethodGet, "/api/v1/status", false},
		{http.MethodPost, "/api/v1/profiles", true},
		{http.MethodPost, "/api/v1/profiles?dry_run=1", true},
		{http.MethodPatch, "/api/v1/profiles/" + p.ID, true},
		{http.MethodDelete, "/api/v1/profiles/" + p.ID, true},
		{http.MethodPost, "/api/v1/tunnel", true},
	}
	for _, rt := range routes {
		body := func() io.Reader { return strings.NewReader(`{"name":"X","config":"","enabled":true}`) }
		wantError(t, e.do(req{method: rt.method, path: rt.path, body: body(), ctype: "application/json", noCookie: true}), http.StatusUnauthorized, "login_required")
		wantError(t, e.do(req{method: rt.method, path: rt.path, body: body(), ctype: "application/json", host: "evil.example:9191"}), http.StatusMisdirectedRequest, "unknown_host")
		if rt.change {
			wantError(t, e.do(req{method: rt.method, path: rt.path, body: body(), ctype: "application/json", noCSRF: true}), http.StatusForbidden, "missing_header")
		}
	}
	if len(e.list()) != 1 || e.r.Link {
		t.Error("a refused request changed something")
	}
	// The app detects Backpocket by this exact text.
	rec := e.do(req{method: http.MethodGet, path: "/api/v1/status", noCookie: true})
	if !strings.Contains(rec.Body.String(), `"error":"login required"`) {
		t.Errorf("detection text changed: %s", rec.Body)
	}
	wantError(t, e.do(req{method: http.MethodGet, path: "/api/v1/nope"}), http.StatusNotFound, "not_found")
}

func TestCreateFromJSONWithPreview(t *testing.T) {
	e := newEnv(t)
	conf := e.conf("10.6.6.9/32", "10.6.6.1", "office.example.net:51820")
	rec := e.json(http.MethodPost, "/api/v1/profiles?dry_run=1", map[string]string{"name": "Office", "config": conf})
	var pre Profile
	if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &pre) != nil {
		t.Fatalf("dry run: %d %s", rec.Code, rec.Body)
	}
	if pre.ID != "" || pre.Name != "Office" || pre.Active || pre.Summary == nil || pre.Summary.Address != "10.6.6.9/32" ||
		pre.Summary.Endpoint != "office.example.net:51820" || pre.Summary.DNS != "10.6.6.1" || !pre.Summary.FullTunnel || !pre.Summary.HasPSK {
		t.Errorf("preview = %+v", pre)
	}
	if len(e.list()) != 0 {
		t.Fatal("a dry run saved the profile")
	}
	if rec := e.json(http.MethodPost, "/api/v1/profiles?dry_run=1", map[string]string{"config": conf}); rec.Code != http.StatusCreated {
		t.Errorf("a preview needs no name yet: %d %s", rec.Code, rec.Body)
	}
	a := e.add("Office", conf)
	b := e.add("Home", e.conf("10.5.5.7/32", "10.5.5.1", "h.example.net:51820"))
	if a.ID == "" || a.ID == b.ID || a.Active || a.CreatedAt != now.Format(time.RFC3339) {
		t.Errorf("created %+v", a)
	}
	list := e.list()
	if len(list) != 2 || list[0].ID != a.ID || list[1].ID != b.ID {
		t.Errorf("list order: %+v", list)
	}
}

func TestCreateFromMultipart(t *testing.T) {
	e := newEnv(t)
	text := e.conf("10.5.5.7/32", "10.5.5.1", "h.example.net:51820")
	file := e.conf("10.6.6.9/32", "", "f.example.net:51820")
	photo := e.conf("10.7.7.2/32", "10.7.7.1", "q.example.net:51820")
	cases := []struct {
		name   string
		fields map[string]string
		files  map[string][]byte
		addr   string
	}{
		{"Pasted", map[string]string{"name": "Pasted", "config": text}, map[string][]byte{"qr": {}}, "10.5.5.7/32"}, // an empty file input is ignored
		{"File", map[string]string{"name": "File"}, map[string][]byte{"file": []byte(file)}, "10.6.6.9/32"},
		{"Photo", map[string]string{"name": "Photo"}, map[string][]byte{"qr": qrPNG(t, photo)}, "10.7.7.2/32"},
	}
	for _, c := range cases {
		rec := e.form("/api/v1/profiles?dry_run=1", c.fields, c.files)
		var pre Profile
		if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &pre) != nil || pre.Summary == nil || pre.Summary.Address != c.addr {
			t.Errorf("%s dry run: %d %s", c.name, rec.Code, rec.Body)
		}
		rec = e.form("/api/v1/profiles", c.fields, c.files)
		var p Profile
		if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &p) != nil || p.Name != c.name || p.Summary.Address != c.addr {
			t.Errorf("%s: %d %s", c.name, rec.Code, rec.Body)
		}
	}
	if got := len(e.list()); got != 3 {
		t.Errorf("%d profiles saved, want 3", got)
	}
}

func TestEveryProfileErrorCode(t *testing.T) {
	e := newEnv(t)
	good := e.conf("10.5.5.7/32", "10.5.5.1", "h.example.net:51820")
	home := e.add("Home", good)
	twoPeers := good + "\n[Peer]\nPublicKey = " + strings.Repeat("B", 43) + "=\nEndpoint = 5.6.7.8:51820\n"
	noise := image.NewGray(image.Rect(0, 0, 300, 300))
	rng := rand.New(rand.NewPCG(3, 4))
	for i := range noise.Pix {
		noise.Pix[i] = uint8(rng.IntN(256))
	}
	var noisePNG, gifData bytes.Buffer
	if err := png.Encode(&noisePNG, noise); err != nil {
		t.Fatal(err)
	}
	if err := gif.Encode(&gifData, noise, nil); err != nil {
		t.Fatal(err)
	}
	post := func(name, config string) *httptest.ResponseRecorder {
		return e.json(http.MethodPost, "/api/v1/profiles", map[string]string{"name": name, "config": config})
	}
	big := good + "#" + strings.Repeat("x", profiles.MaxConfigSize) + "\n"

	wantError(t, post("Bad", "this is not a config"), http.StatusBadRequest, "invalid_config")
	wantError(t, post("Two", twoPeers), http.StatusBadRequest, "too_many_peers")
	wantError(t, post("Half", "[Interface]\nAddress = 10.5.5.7/32\n"), http.StatusBadRequest, "missing_field")
	wantError(t, post("Empty", ""), http.StatusBadRequest, "missing_field")
	wantError(t, post("   ", good), http.StatusBadRequest, "name_required")
	wantError(t, post(strings.Repeat("n", 41), good), http.StatusBadRequest, "name_too_long")
	wantError(t, post("HOME", good), http.StatusConflict, "name_taken")
	wantError(t, post("Big", big), http.StatusRequestEntityTooLarge, "too_large")
	wantError(t, e.do(req{method: http.MethodPost, path: "/api/v1/profiles", ctype: "application/json",
		body: strings.NewReader(`{"name":"Huge","config":"` + strings.Repeat("y", 70<<10) + `"}`)}), http.StatusRequestEntityTooLarge, "too_large")
	wantError(t, e.form("/api/v1/profiles", map[string]string{"name": "F"}, map[string][]byte{"file": []byte(big)}), http.StatusRequestEntityTooLarge, "too_large")
	wantError(t, e.form("/api/v1/profiles", map[string]string{"name": "I"}, map[string][]byte{"qr": make([]byte, 10<<20+1)}), http.StatusRequestEntityTooLarge, "too_large")
	wantError(t, e.form("/api/v1/profiles", map[string]string{"name": "N"}, map[string][]byte{"qr": noisePNG.Bytes()}), http.StatusBadRequest, "qr_not_found")
	wantError(t, e.form("/api/v1/profiles", map[string]string{"name": "U"}, map[string][]byte{"qr": qrPNG(t, "https://example.com/")}), http.StatusBadRequest, "qr_not_wireguard")
	wantError(t, e.form("/api/v1/profiles", map[string]string{"name": "G"}, map[string][]byte{"qr": gifData.Bytes()}), http.StatusUnsupportedMediaType, "unsupported_image")
	wantError(t, e.form("/api/v1/profiles", map[string]string{"name": "H"}, map[string][]byte{"qr": []byte("\x00\x00\x00\x18ftypheic")}), http.StatusUnsupportedMediaType, "unsupported_image")
	wantError(t, e.form("/api/v1/profiles", map[string]string{"name": "Q", "config": good}, map[string][]byte{"file": []byte(good)}), http.StatusBadRequest, "bad_request")
	wantError(t, e.do(req{method: http.MethodPost, path: "/api/v1/profiles", ctype: "application/json", body: strings.NewReader("{")}), http.StatusBadRequest, "bad_request")
	wantError(t, e.do(req{method: http.MethodPost, path: "/api/v1/profiles", ctype: "text/plain", body: strings.NewReader(good)}), http.StatusBadRequest, "bad_request")
	// Dry runs answer the same codes.
	wantError(t, e.json(http.MethodPost, "/api/v1/profiles?dry_run=1", map[string]string{"name": "home", "config": good}), http.StatusConflict, "name_taken")
	wantError(t, e.json(http.MethodPost, "/api/v1/profiles?dry_run=1", map[string]string{"config": twoPeers}), http.StatusBadRequest, "too_many_peers")

	for i := len(e.d.Profiles.List()); i < profiles.MaxProfiles; i++ {
		e.add(fmt.Sprintf("P%d", i), good)
	}
	wantError(t, post("One more", good), http.StatusConflict, "limit_reached")
	wantError(t, e.json(http.MethodPost, "/api/v1/profiles?dry_run=1", map[string]string{"name": "One more", "config": good}), http.StatusConflict, "limit_reached")

	// Rename.
	rec := e.json(http.MethodPatch, "/api/v1/profiles/"+home.ID, map[string]string{"name": " Home sweet home "})
	var renamed Profile
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &renamed) != nil || renamed.ID != home.ID || renamed.Name != "Home sweet home" {
		t.Errorf("rename: %d %s", rec.Code, rec.Body)
	}
	wantError(t, e.json(http.MethodPatch, "/api/v1/profiles/"+home.ID, map[string]string{"name": "p1"}), http.StatusConflict, "name_taken")
	wantError(t, e.json(http.MethodPatch, "/api/v1/profiles/"+home.ID, map[string]string{"name": ""}), http.StatusBadRequest, "name_required")
	wantError(t, e.json(http.MethodPatch, "/api/v1/profiles/"+home.ID, map[string]string{}), http.StatusBadRequest, "name_required")
	wantError(t, e.json(http.MethodPatch, "/api/v1/profiles/"+home.ID, map[string]string{"name": strings.Repeat("n", 41)}), http.StatusBadRequest, "name_too_long")
	wantError(t, e.json(http.MethodPatch, "/api/v1/profiles/zzzzzzzz", map[string]string{"name": "X"}), http.StatusNotFound, "not_found")
	wantError(t, e.json(http.MethodPatch, "/api/v1/profiles/..%2F..%2Fetc", map[string]string{"name": "X"}), http.StatusNotFound, "not_found")
	wantError(t, e.do(req{method: http.MethodDelete, path: "/api/v1/profiles/zzzzzzzz"}), http.StatusNotFound, "not_found")
}

func TestDeleteAndTheActiveProfile(t *testing.T) {
	e := newEnv(t)
	a := e.add("A", e.conf("10.5.5.7/32", "10.5.5.1", "a.example.net:51820"))
	b := e.add("B", e.conf("10.6.6.9/32", "10.6.6.1", "b.example.net:51820"))
	wantError(t, e.json(http.MethodPost, "/api/v1/tunnel", map[string]bool{"enabled": true}), http.StatusConflict, "no_profile")
	if e.r.Link || e.r.KillSwitch() {
		t.Fatal("a refused switch-on changed the router")
	}
	wantError(t, e.json(http.MethodPost, "/api/v1/tunnel", map[string]any{"enabled": true, "profile": "zzzzzzzz"}), http.StatusNotFound, "not_found")
	if rec := e.json(http.MethodPost, "/api/v1/tunnel", map[string]any{"enabled": true, "profile": a.ID}); rec.Code != http.StatusOK {
		t.Fatalf("on with A: %d %s", rec.Code, rec.Body)
	}
	wantError(t, e.do(req{method: http.MethodDelete, path: "/api/v1/profiles/" + a.ID}), http.StatusConflict, "active_profile")
	if rec := e.do(req{method: http.MethodDelete, path: "/api/v1/profiles/" + b.ID}); rec.Code != http.StatusNoContent || rec.Body.Len() != 0 {
		t.Fatalf("delete inactive: %d %s", rec.Code, rec.Body)
	}
	if rec := e.json(http.MethodPost, "/api/v1/tunnel", map[string]bool{"enabled": false}); rec.Code != http.StatusOK {
		t.Fatalf("off: %d", rec.Code)
	}
	if rec := e.do(req{method: http.MethodDelete, path: "/api/v1/profiles/" + a.ID}); rec.Code != http.StatusNoContent {
		t.Fatalf("delete active while off: %d %s", rec.Code, rec.Body)
	}
	var st persisted
	raw, _ := os.ReadFile(e.d.StatePath)
	if json.Unmarshal(raw, &st) != nil || st.Profile != "" || st.Enabled {
		t.Errorf("state after deleting the active profile: %s", raw)
	}
	if v := e.status(); v.ActiveProfile != nil || v.Profile != nil {
		t.Errorf("status still names a profile: %+v", v)
	}
	wantError(t, e.json(http.MethodPost, "/api/v1/tunnel", map[string]bool{"enabled": true}), http.StatusConflict, "no_profile")
}

func TestSwitchWhileOnThroughTheAPI(t *testing.T) {
	e := newEnv(t)
	a := e.add("A", e.conf("10.5.5.7/32", "10.5.5.1", "a.example.net:51820"))
	b := e.add("B", e.conf("10.6.6.9/32", "10.6.6.1", "b.example.net:51820"))
	if rec := e.json(http.MethodPost, "/api/v1/tunnel", map[string]any{"enabled": true, "profile": a.ID}); rec.Code != http.StatusOK {
		t.Fatalf("on: %d %s", rec.Code, rec.Body)
	}
	e.r.After = func(call string) {
		if !e.r.KillSwitch() {
			t.Fatalf("kill switch missing after %q", call)
		}
	}
	start := len(e.r.Calls)
	rec := e.json(http.MethodPost, "/api/v1/tunnel", map[string]any{"enabled": true, "profile": b.ID})
	var v View
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &v) != nil {
		t.Fatalf("switch: %d %s", rec.Code, rec.Body)
	}
	if v.ActiveProfile == nil || v.ActiveProfile.ID != b.ID || v.ActiveProfile.Name != "B" || v.Profile == nil || v.Profile.Address != "10.6.6.9/32" {
		t.Errorf("status after the switch: %+v", v)
	}
	if got := e.r.DNSTargets(); !slices.Equal(got, []string{"10.6.6.1", "10.6.6.1"}) {
		t.Errorf("DNS redirect = %v", got)
	}
	calls := e.r.Calls[start:]
	steerOn := slices.Index(calls, "ip rule add iif br-lan lookup 100 pref 90")
	flush := slices.IndexFunc(calls, func(c string) bool { return strings.HasPrefix(c, "conntrack -D") })
	if steerOn < 0 || flush < steerOn {
		t.Errorf("LAN connections must be flushed after the switch: steering %d, flush %d", steerOn, flush)
	}
	list := e.list()
	if list[0].Active || !list[1].Active {
		t.Errorf("active flags: %+v", list)
	}

	// A's home goes away: switching back to A fails closed and says why.
	e.fail[a.Summary.Endpoint] = true
	start = len(e.r.Calls)
	if rec := e.json(http.MethodPost, "/api/v1/tunnel", map[string]any{"enabled": true, "profile": a.ID}); rec.Code != http.StatusBadGateway {
		t.Fatalf("failed switch: %d %s", rec.Code, rec.Body)
	}
	// Flows offloaded in hardware must be cut even though the switch failed.
	if !slices.ContainsFunc(e.r.Calls[start:], func(c string) bool { return strings.HasPrefix(c, "conntrack -D") }) {
		t.Error("a failed switch must still flush the LAN connections")
	}
	if v := e.status(); v.LastError == "" || v.ActiveProfile.ID != a.ID || v.State != "connecting" || e.r.Steering() {
		t.Errorf("after a failed switch: %+v steering=%v", v, e.r.Steering())
	}
	e.d.Tick() // the watchdog keeps trying A and keeps traffic held
	if e.r.Steering() {
		t.Error("the watchdog steered LAN traffic into the old profile")
	}
	if rec := e.json(http.MethodPost, "/api/v1/tunnel", map[string]any{"enabled": true, "profile": b.ID}); rec.Code != http.StatusOK {
		t.Fatalf("switch back: %d %s", rec.Code, rec.Body)
	}
	if v := e.status(); v.LastError != "" || !e.r.Steering() {
		t.Errorf("after switching back: %+v", v)
	}
	e.r.After = nil // switching off removes the kill switch, as it should
	// Choosing a profile while off changes nothing on the router.
	if rec := e.json(http.MethodPost, "/api/v1/tunnel", map[string]bool{"enabled": false}); rec.Code != http.StatusOK {
		t.Fatal(rec.Code)
	}
	n := len(e.r.Calls)
	if rec := e.json(http.MethodPost, "/api/v1/tunnel", map[string]any{"enabled": false, "profile": a.ID}); rec.Code != http.StatusOK {
		t.Fatal(rec.Code)
	}
	for _, c := range e.r.Calls[n:] {
		if c != "ip rule show" && c != "ip -6 rule show" { // reads only
			t.Errorf("selecting a profile while off ran %q", c)
		}
	}
	if v := e.status(); v.Enabled || v.ActiveProfile == nil || v.ActiveProfile.ID != a.ID {
		t.Errorf("selection while off: %+v", v)
	}
}

// No response body and no log line may ever contain a private or preshared
// key, on any path, including configs with keys in the wrong place.
func TestNoResponseOrLogLeaksAKey(t *testing.T) {
	e := newEnv(t)
	a := e.add("A", e.conf("10.5.5.7/32", "10.5.5.1", "a.example.net:51820"))
	confB := e.conf("10.6.6.9/32", "10.6.6.1", "b.example.net:51820")
	e.form("/api/v1/profiles?dry_run=1", map[string]string{"name": "B"}, map[string][]byte{"qr": qrPNG(t, confB)})
	b := e.form("/api/v1/profiles", map[string]string{"name": "B"}, map[string][]byte{"file": []byte(confB)})
	var pb Profile
	_ = json.Unmarshal(b.Body.Bytes(), &pb)
	e.list()
	e.json(http.MethodPost, "/api/v1/tunnel", map[string]any{"enabled": true, "profile": a.ID})
	e.json(http.MethodPost, "/api/v1/tunnel", map[string]any{"enabled": true, "profile": pb.ID})
	e.status()
	e.json(http.MethodPatch, "/api/v1/profiles/"+a.ID, map[string]string{"name": "A2"})
	// Keys pasted into the wrong fields, damaged, or doubled.
	k := e.conf("10.7.7.7/32", "", "c.example.net:1")
	priv := e.secrets[len(e.secrets)-2]
	for _, bad := range []string{
		strings.Replace(k, "Address = 10.7.7.7/32", "Address = "+priv, 1),
		strings.Replace(k, "Endpoint = c.example.net:1", "Endpoint = "+priv, 1),
		strings.Replace(k, "PrivateKey = "+priv, "PrivateKey = "+priv+"x", 1),
		priv + "\n" + k,
		k + "\n[Peer]\nPublicKey = " + priv + "\nEndpoint = d.example.net:1\n",
	} {
		e.json(http.MethodPost, "/api/v1/profiles", map[string]string{"name": "Bad", "config": bad})
		e.json(http.MethodPost, "/api/v1/profiles?dry_run=1", map[string]string{"name": "Bad", "config": bad})
		e.form("/api/v1/profiles", map[string]string{"name": "Bad"}, map[string][]byte{"qr": qrPNG(t, bad)})
	}
	e.json(http.MethodPost, "/api/v1/tunnel", map[string]bool{"enabled": false})
	e.d.Tick()
	if len(e.bodies) < 20 {
		t.Fatalf("only %d responses checked", len(e.bodies))
	}
	all := strings.Join(e.bodies, "\n") + "\n" + e.logs.String()
	for _, s := range e.secrets {
		for _, form := range []string{s, strings.TrimRight(s, "="), s[:20]} {
			if strings.Contains(all, form) {
				t.Fatalf("a key leaked into a response or the log: %.8s...", form)
			}
		}
	}
}
