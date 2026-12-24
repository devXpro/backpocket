// Package fakeworld is a pretend U60 Pro for Backpocket Setup's tests and
// demo: the stock web API (login, salt, lockout, the USB debugging call,
// reboot), Backpocket's API on its own port, and an adb that sees the router
// only while USB debugging is on and the cable carries data.
//
// The fake adb is an ordinary executable: the test binary (or the demo
// binary) itself, started with BACKPOCKET_FAKEADB_URL set, forwards its
// arguments to the World over HTTP. Call RunAdbIfChild first thing in
// TestMain or main.
package fakeworld

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/devXpro/backpocket/internal/auth"
)

// Backpocket kinds that can answer on :9191.
const (
	BPNone    = "none"
	BPLegacy  = "legacy"
	BPCurrent = "current"
)

// World is the fake router. Set its fields before Start; afterwards use
// Lock/Unlock or the helper methods, since the servers run concurrently.
type World struct {
	sync.Mutex

	// Stock firmware.
	Password     string
	Model        string // "MU5250"
	Firmware     string // integrate_version
	NoUSBCall    bool   // the firmware has no zwrt_bsp.usb at all
	SetRefused   bool   // list works, set answers status 3 (CN B28+)
	UCIDenied    bool   // anonymous uci get refused: the glance falls back to config.json and /version
	FailsLeft    int
	LockFor      time.Duration
	LockedUntil  time.Time
	USBMode      string   // "user" (B02's boot mode), "debug", or whatever NormalMode says
	NormalMode   string   // the mode the router boots in: "user" on B02
	USBSets      []string // every mode set through zwrt_bsp.usb set (HTTP and adb), in order
	AutoUpdate   string   // dm_update_mode "1" or "0"
	RebootDelay  time.Duration
	SessionTTL   time.Duration
	Unreachable  bool // the stock web doesn't answer (rebooting)
	NetworkDown  bool // only the network to the router is gone (the computer's link was the USB cable); adb still works
	Rebooted     int
	DataCable    bool // false: a charge-only cable, adb never sees the router
	NoPermission bool // Linux without the udev rule: adb lists "no permissions"
	OtherDevices []string
	ShellDelay   time.Duration // demo: each adb call takes this long
	LoginDelay   time.Duration // demo: each password check takes this long

	// Router files under /data and /tmp (path -> content), and rc.local's hook.
	Files     map[string][]byte
	Hook      string // "installed", "legacy" or "absent"
	Problems  []string
	UnusualRC bool     // rc.local isn't shaped like the stock file: hook install and remove refuse (rclocal_unusual)
	HookCalls []string // every "hook install" invocation, with its flags
	Conflicts []string

	// Backpocket on :9191 when the stock web is up.
	BP        string // BPNone, BPLegacy or BPCurrent
	BPVersion string
	// RefuseBrowsers drops browser requests (a Mozilla user agent) on :9191,
	// as macOS does for a browser without Local Network permission. Setup's
	// own Go client still gets through.
	RefuseBrowsers bool

	// Logs, for assertions: ubus calls over HTTP and adb invocations.
	UbusLog []string
	ADBLog  []string

	salt     string
	sessions map[string]time.Time
	adbUp    bool

	Stock *httptest.Server
	BPSrv *httptest.Server
	ADB   *httptest.Server
}

// New returns a stock B02 router with a working USB debugging call and a data
// cable plugged in, Backpocket not installed.
func New() *World {
	return &World{
		Password: "admin-pass", Model: "MU5250", Firmware: "STD_PL_MU5250V1.0.0B02",
		FailsLeft: 5, LockFor: 300 * time.Second, USBMode: "user", NormalMode: "user", AutoUpdate: "1",
		RebootDelay: 50 * time.Millisecond, SessionTTL: 300 * time.Second, DataCable: true,
		Files: map[string][]byte{"/etc/rc.local": []byte(stockRC)}, Hook: "absent", BP: BPNone,
	}
}

// Start runs the three servers.
func (w *World) Start() {
	w.salt = randHex(32)
	w.sessions = map[string]time.Time{}
	w.Stock = httptest.NewServer(http.HandlerFunc(w.serveStock))
	w.BPSrv = httptest.NewServer(http.HandlerFunc(w.serveBP))
	w.ADB = httptest.NewServer(http.HandlerFunc(w.serveADB))
}

// Close stops the servers.
func (w *World) Close() {
	for _, s := range []*httptest.Server{w.Stock, w.BPSrv, w.ADB} {
		if s != nil {
			s.CloseClientConnections()
			s.Close()
		}
	}
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return strings.ToUpper(hex.EncodeToString(b))
}

// drop closes the connection without an answer: what a rebooting router does.
func drop(rw http.ResponseWriter) {
	if hj, ok := rw.(http.Hijacker); ok {
		if conn, _, err := hj.Hijack(); err == nil {
			_ = conn.Close()
			return
		}
	}
	rw.WriteHeader(http.StatusServiceUnavailable)
}

func (w *World) serveStock(rw http.ResponseWriter, r *http.Request) {
	w.Lock()
	down := w.Unreachable || w.NetworkDown
	w.Unlock()
	if down {
		drop(rw)
		return
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/config.json":
		w.Lock()
		model := w.Model
		w.Unlock()
		_ = json.NewEncoder(rw).Encode(map[string]any{"DEVICE_MODEL": model, "MAX_LOGIN_COUNT": 5})
	case r.Method == http.MethodGet && r.URL.Path == "/version":
		w.Lock()
		fw := strings.ReplaceAll(w.Firmware, "_", "")
		w.Unlock()
		_, _ = fmt.Fprintf(rw, "software_version=WEB_%s\ninner_software_version=WEB_%s\n", fw, fw)
	case r.Method == http.MethodPost && r.URL.Path == "/ubus/":
		w.serveUbus(rw, r)
	default:
		http.NotFound(rw, r)
	}
}

// stockAnonymous is the session id of a caller that hasn't signed in.
const stockAnonymous = "00000000000000000000000000000000"

type rpcReq struct {
	ID     int   `json:"id"`
	Params []any `json:"params"`
}

func (w *World) serveUbus(rw http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Origin") == "" || r.Header.Get("Referer") == "" {
		http.Error(rw, "forbidden", http.StatusForbidden) // B02 wants both
		return
	}
	var reqs []rpcReq
	if err := json.NewDecoder(r.Body).Decode(&reqs); err != nil {
		http.Error(rw, "bad", http.StatusBadRequest)
		return
	}
	out := make([]map[string]any, 0, len(reqs))
	for _, q := range reqs {
		if len(q.Params) != 4 {
			out = append(out, map[string]any{"jsonrpc": "2.0", "id": q.ID, "error": map[string]any{"code": -32600}})
			continue
		}
		sid, _ := q.Params[0].(string)
		obj, _ := q.Params[1].(string)
		method, _ := q.Params[2].(string)
		args, _ := q.Params[3].(map[string]any)
		// B02 refuses a signed-in call that carries "Z-Mode: 1", valid session or not (measured live 2026-12-24).
		if r.Header.Get("Z-Mode") == "1" && sid != stockAnonymous {
			out = append(out, map[string]any{"jsonrpc": "2.0", "id": q.ID,
				"error": map[string]any{"code": -32002, "message": "Access denied"}})
			continue
		}
		if method == "web_login" {
			w.Lock()
			delay := w.LoginDelay
			w.Unlock()
			time.Sleep(delay)
		}
		reply := w.ubus(sid, obj, method, args)
		reply["jsonrpc"] = "2.0"
		reply["id"] = q.ID
		out = append(out, reply)
	}
	_ = json.NewEncoder(rw).Encode(out)
}

func ok(p map[string]any) map[string]any {
	if p == nil {
		return map[string]any{"result": []any{0}}
	}
	return map[string]any{"result": []any{0, p}}
}

func status(n int) map[string]any { return map[string]any{"result": []any{n}} }

func rpcErr(code int) map[string]any {
	return map[string]any{"error": map[string]any{"code": code, "message": "Access denied"}}
}

func (w *World) ubus(sid, obj, method string, args map[string]any) map[string]any {
	w.Lock()
	defer w.Unlock()
	w.UbusLog = append(w.UbusLog, obj+" "+method)
	now := time.Now()
	authed := false
	if exp, ok := w.sessions[sid]; ok && now.Before(exp) {
		authed = true
		w.sessions[sid] = now.Add(w.SessionTTL)
	}
	switch obj + " " + method {
	case "zwrt_web web_login_info":
		return ok(w.loginInfo(now))
	case "zwrt_web web_login":
		if now.Before(w.LockedUntil) {
			return ok(map[string]any{"result": "3"})
		}
		if args["password"] == auth.StockHash(w.Password, w.salt) {
			w.FailsLeft = 5
			id := strings.ToLower(randHex(16))
			w.sessions[id] = now.Add(w.SessionTTL)
			w.salt = randHex(32)
			return ok(map[string]any{"result": "0", "ubus_rpc_session": id, "timeout": 300})
		}
		w.FailsLeft--
		if w.FailsLeft <= 0 {
			w.LockedUntil = now.Add(w.LockFor)
		}
		return ok(map[string]any{"result": "1"})
	case "zwrt_web web_logout":
		delete(w.sessions, sid)
		return ok(nil)
	case "uci get":
		if args["config"] != "zwrt_common_info" || (!authed && w.UCIDenied) {
			return status(6)
		}
		return ok(map[string]any{"values": map[string]any{
			"model_name": w.Model, "integrate_version": w.Firmware,
			"wa_inner_version": "BD_" + strings.ReplaceAll(w.Firmware, "_", ""),
		}})
	}
	if !authed {
		return rpcErr(-32002)
	}
	switch obj + " " + method {
	case "zwrt_bsp.usb list":
		if w.NoUSBCall {
			return rpcErr(-32000)
		}
		// The real B02 shape (the owner's router).
		return ok(map[string]any{"mode": w.USBMode, "typec_cc": "cc1", "connect": 1, "usb2rj45": 0})
	case "zwrt_bsp.usb set":
		if w.NoUSBCall {
			return rpcErr(-32000)
		}
		if w.SetRefused {
			return status(3)
		}
		mode, _ := args["mode"].(string)
		if mode != "debug" && mode != "user" && mode != "rndis" {
			return status(2)
		}
		w.USBMode = mode
		w.USBSets = append(w.USBSets, mode)
		return ok(map[string]any{"result": "success"})
	}
	return status(3)
}

func (w *World) loginInfo(now time.Time) map[string]any {
	left := "-1"
	if now.Before(w.LockedUntil) {
		left = fmt.Sprint(int(w.LockedUntil.Sub(now).Seconds() + 0.999))
	} else if w.FailsLeft <= 0 {
		w.FailsLeft = 5
	}
	return map[string]any{"zte_web_sault": w.salt, "login_fail_num": fmt.Sprint(w.FailsLeft),
		"login_fail_lock_lefttime": left}
}

// ExpireSessions ends every admin session, as an idle timeout does.
func (w *World) ExpireSessions() {
	w.Lock()
	defer w.Unlock()
	w.sessions = map[string]time.Time{}
}

func (w *World) serveBP(rw http.ResponseWriter, r *http.Request) {
	w.Lock()
	kind, version, down, password := w.BP, w.BPVersion, w.Unreachable, w.Password
	if w.RefuseBrowsers && strings.Contains(r.UserAgent(), "Mozilla") {
		down = true
	}
	w.Unlock()
	if down || kind == BPNone {
		drop(rw)
		return
	}
	writeJSON := func(code int, v any) {
		rw.Header().Set("Content-Type", "application/json")
		rw.WriteHeader(code)
		_ = json.NewEncoder(rw).Encode(v)
	}
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/login":
		if r.Header.Get("X-Backpocket") != "1" && r.Header.Get("X-Homenet") != "1" {
			writeJSON(http.StatusForbidden, map[string]string{"code": "missing_header"})
			return
		}
		var body struct {
			Password string `json:"password"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Password != password {
			writeJSON(http.StatusUnauthorized, map[string]string{"code": "wrong_password"})
			return
		}
		http.SetCookie(rw, &http.Cookie{Name: "backpocket_session", Value: "s1", Path: "/"})
		writeJSON(http.StatusOK, map[string]bool{"ok": true})
	case r.URL.Path == "/api/v1/system" && kind == BPCurrent:
		if c, err := r.Cookie("backpocket_session"); err != nil || c.Value != "s1" {
			writeJSON(http.StatusUnauthorized, map[string]string{"code": "login_required", "error": "login required"})
			return
		}
		writeJSON(http.StatusOK, map[string]any{"version": version, "commit": "abc1234"})
	default:
		writeJSON(http.StatusNotFound, map[string]string{"code": "not_found", "error": "not found"})
	}
}

// Reboot is what device_reboot does: the port goes back to normal, the
// router disappears for RebootDelay, and comes back with whatever its files
// and rc.local say.
func (w *World) reboot() {
	w.Lock()
	w.Rebooted++
	w.Unreachable = true
	w.USBMode = w.NormalMode
	w.adbUp = false
	w.sessions = map[string]time.Time{}
	delay := w.RebootDelay
	for p := range w.Files {
		if strings.HasPrefix(p, "/tmp/") {
			delete(w.Files, p)
		}
	}
	w.Unlock()
	time.AfterFunc(delay, func() {
		w.Lock()
		defer w.Unlock()
		w.Unreachable = false
		w.BP = BPNone
		switch {
		case w.Hook == "installed" && w.exists("/data/backpocket/backpocket") && !w.exists("/data/backpocket/DISABLE"):
			w.BP = BPCurrent
			w.BPVersion = stubVersion(w.Files["/data/backpocket/backpocket"])
		case w.Hook == "legacy" && w.exists("/data/homenet/homenet"):
			w.BP = BPLegacy
		}
	})
}

func (w *World) exists(path string) bool {
	if _, ok := w.Files[path]; ok {
		return true
	}
	prefix := strings.TrimRight(path, "/") + "/"
	for p := range w.Files {
		if strings.HasPrefix(p, prefix) {
			return true
		}
	}
	return false
}

// stubVersion reads "version=X" from a stub binary's text.
func stubVersion(b []byte) string {
	for _, line := range strings.Split(string(b), "\n") {
		if i := strings.Index(line, "version="); i >= 0 {
			return strings.Fields(line[i+len("version="):])[0]
		}
	}
	return "unknown"
}

// InstallLegacy puts the owner's old homenet install on the router.
func (w *World) InstallLegacy() {
	w.Lock()
	defer w.Unlock()
	w.Files["/data/homenet/homenet"] = []byte("old binary")
	w.Files["/data/homenet/start.sh"] = []byte("#!/bin/sh\n")
	w.Files["/data/homenet/state.json"] = []byte(`{"enabled": true}`)
	w.Files["/data/homenet/serve.log"] = []byte("homenet serve: started\nPrivateKey = c2VjcmV0c2VjcmV0c2VjcmV0c2VjcmV0c2VjcmV0MDA=\n")
	w.Files["/etc/rc.local"] = []byte(strings.Replace(stockRC, "\nexit 0\n", "\n"+LegacyLine+"\nexit 0\n", 1))
	w.Hook = "legacy"
	w.BP = BPLegacy
}

// InstallCurrent puts a current Backpocket build on the router.
func (w *World) InstallCurrent(version string, hook bool) {
	w.Lock()
	defer w.Unlock()
	w.Files["/data/backpocket/backpocket"] = []byte("#!/bin/sh\n# backpocket stub version=" + version + "\n")
	w.Files["/data/backpocket/start.sh"] = []byte("#!/bin/sh\n")
	w.Files["/data/backpocket/backpocket.log"] = []byte("backpocket: serving on :9191\n")
	if hook {
		w.Hook = "installed"
		w.rcEdit(true)
		w.BP = BPCurrent
		w.BPVersion = version
	} else {
		w.Hook = "absent" // a firmware update reset rc.local
		w.BP = BPNone
	}
}

// Paths lists the router's files, sorted.
func (w *World) Paths() []string {
	w.Lock()
	defer w.Unlock()
	var out []string
	for p := range w.Files {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

func sum(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// The rc.local lines. LegacyLine is exactly what the owner's router has (with
// its trailing comment), directly before "exit 0".
const (
	HookLine   = "[ -x /data/backpocket/start.sh ] && ( /data/backpocket/start.sh >/dev/null 2>&1 & ) # backpocket"
	LegacyLine = "[ -x /data/homenet/start.sh ] && ( /data/homenet/start.sh >/dev/null 2>&1 & ) # homenet autostart"
	legacyCmd  = "[ -x /data/homenet/start.sh ] && ( /data/homenet/start.sh >/dev/null 2>&1 & )"
	stockRC    = "#!/bin/sh /etc/rc.common\n# Put your custom commands here that should be executed once\n# the system init finished. By default this file does nothing.\n\nexit 0\n"
)

// rcEdit rewrites /etc/rc.local: drops the legacy line (with or without its
// comment) and Backpocket's line, then adds Backpocket's line before the
// final "exit 0" when hook is set.
func (w *World) rcEdit(hook bool) {
	var out []string
	for _, l := range strings.Split(strings.TrimSuffix(string(w.Files["/etc/rc.local"]), "\n"), "\n") {
		if strings.HasPrefix(l, legacyCmd) || l == HookLine {
			continue
		}
		if hook && l == "exit 0" {
			out = append(out, HookLine)
		}
		out = append(out, l)
	}
	w.Files["/etc/rc.local"] = []byte(strings.Join(out, "\n") + "\n")
}
