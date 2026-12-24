// Package stock talks to the router's own web API (the stock ZTE web admin) the
// way its login page does: plain HTTP to /ubus/ with JSON-RPC batches, the
// zero session before sign-in, and the salted SHA-256 login.
//
// Rules this client keeps:
//   - a password is sent once per Login call and never retried on its own:
//     five failures lock every client out for minutes;
//   - a lock the router reports is honoured without sending the password;
//   - the password is never logged, stored or put into an error.
package stock

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/devXpro/backpocket/internal/auth"
)

// AnonymousSession is the session id of a client that is not signed in.
const AnonymousSession = "00000000000000000000000000000000"

// MaxAttempts is the stock MAX_LOGIN_COUNT; DefaultLockSeconds is what the
// stock login page shows when the lock time is empty.
const (
	MaxAttempts        = 5
	DefaultLockSeconds = 300
)

// Ubus status codes and JSON-RPC error codes that matter here.
const (
	statusMethodNotFound = 3
	statusNotFound       = 4
	rpcMethodNotFound    = -32601
	rpcAccessDenied      = -32002
	rpcObjectNotFound    = -32000
)

// ErrNotOffered means the firmware has no USB debugging call: the object or
// method is missing, or the router refuses it to a signed-in admin.
var ErrNotOffered = errors.New("the firmware doesn't offer USB debugging")

// ErrNotRouter means nothing at the address answers like a ZTE router.
var ErrNotRouter = errors.New("no ZTE router answers here")

// ErrSessionExpired means the admin session ended (idle timeout or another
// login took it over).
var ErrSessionExpired = errors.New("the router's admin session ended")

// WrongPasswordError is a rejected password with the attempts left.
type WrongPasswordError struct{ AttemptsLeft int }

func (e *WrongPasswordError) Error() string {
	return fmt.Sprintf("wrong password, %d attempts left", e.AttemptsLeft)
}

// LockedError is the stock lockout after too many failures.
type LockedError struct{ Seconds int }

func (e *LockedError) Error() string { return fmt.Sprintf("login locked for %d s", e.Seconds) }

// StatusError is a ubus call that answered with a non-zero status or an
// RPC error.
type StatusError struct {
	Object, Method string
	Status         int // ubus status, 0 when the reply was an RPC error
	Code           int // JSON-RPC error code, 0 when the reply was a status
}

func (e *StatusError) Error() string {
	if e.Code != 0 {
		return fmt.Sprintf("%s %s: rpc error %d", e.Object, e.Method, e.Code)
	}
	return fmt.Sprintf("%s %s: ubus status %d", e.Object, e.Method, e.Status)
}

// Client is one router's stock web API. Base is "http://192.168.0.1" or a
// test server's URL. The zero HTTP client uses a 10 s timeout.
type Client struct {
	Base string
	HTTP *http.Client

	mu      sync.Mutex
	session string
	nextID  int
}

// New returns a client for base with sensible timeouts.
func New(base string) *Client {
	return &Client{Base: strings.TrimRight(base, "/"), HTTP: &http.Client{Timeout: 10 * time.Second}}
}

// Call is one ubus call of a batch.
type Call struct {
	Object, Method string
	Args           map[string]any
}

// Result is one element of a batch reply.
type Result struct {
	Status  int            // ubus status; 0 is success
	Code    int            // JSON-RPC error code; 0 when none
	Payload map[string]any // result[1], empty when absent
}

// OK reports a successful call.
func (r Result) OK() bool { return r.Code == 0 && r.Status == 0 }

func (r Result) err(c Call) error {
	if r.OK() {
		return nil
	}
	if r.Code == rpcAccessDenied {
		return &StatusError{Object: c.Object, Method: c.Method, Code: r.Code}
	}
	return &StatusError{Object: c.Object, Method: c.Method, Status: r.Status, Code: r.Code}
}

// Session returns the current session id (the zero session when signed out).
func (c *Client) Session() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.session == "" {
		return AnonymousSession
	}
	return c.session
}

func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 10 * time.Second}
}

// Batch sends calls in one POST with session sid, the way the stock web does.
func (c *Client) Batch(ctx context.Context, sid string, calls ...Call) ([]Result, error) {
	c.mu.Lock()
	first := c.nextID + 1
	c.nextID += len(calls)
	c.mu.Unlock()

	reqs := make([]map[string]any, len(calls))
	for i, call := range calls {
		args := call.Args
		if args == nil {
			args = map[string]any{}
		}
		reqs[i] = map[string]any{
			"jsonrpc": "2.0", "id": first + i, "method": "call",
			"params": []any{sid, call.Object, call.Method, args},
		}
	}
	body, err := json.Marshal(reqs)
	if err != nil {
		return nil, err
	}
	url := fmt.Sprintf("%s/ubus/?t=%d", c.Base, time.Now().UnixMilli())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	// B02 refuses requests without the Referer and Origin a browser sends.
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/javascript, */*; q=0.01")
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	req.Header.Set("Origin", c.Base)
	req.Header.Set("Referer", c.Base+"/")
	// No Z-Mode or Z-Tag: on the owner's B02 any signed-in call carrying "Z-Mode: 1" and "Z-Tag" is refused with
	// -32002 "Access denied", even with a valid session (measured live 2026-12-24), while the same call without them
	// goes through. The stock page's own scripts and the known working tools (open-u60-pro's setup.sh, openadb) send
	// none either.
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("router answered HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	return parseBatch(raw, len(calls), first)
}

type rpcReply struct {
	ID     *int `json:"id"`
	Result []json.RawMessage
	Error  *struct {
		Code int `json:"code"`
	} `json:"error"`
}

func parseBatch(raw []byte, n, first int) ([]Result, error) {
	var items []rpcReply
	if err := json.Unmarshal(raw, &items); err != nil {
		var one rpcReply
		if err2 := json.Unmarshal(raw, &one); err2 != nil {
			return nil, fmt.Errorf("router reply is not JSON-RPC")
		}
		items = []rpcReply{one}
	}
	out := make([]Result, n)
	for i := range out {
		out[i] = Result{Status: -1}
	}
	for pos, it := range items {
		idx := pos
		if it.ID != nil {
			idx = *it.ID - first
		}
		if idx < 0 || idx >= n {
			continue
		}
		r := Result{Payload: map[string]any{}}
		switch {
		case it.Error != nil:
			r.Code = it.Error.Code
		case len(it.Result) == 0:
			r.Status = -1
		default:
			if err := json.Unmarshal(it.Result[0], &r.Status); err != nil {
				r.Status = -1
			}
			if len(it.Result) > 1 {
				_ = json.Unmarshal(it.Result[1], &r.Payload)
			}
		}
		out[idx] = r
	}
	return out, nil
}

// call sends one call with the current session.
func (c *Client) call(ctx context.Context, call Call) (map[string]any, error) {
	res, err := c.Batch(ctx, c.Session(), call)
	if err != nil {
		return nil, err
	}
	if err := res[0].err(call); err != nil {
		return nil, err
	}
	return res[0].Payload, nil
}

// LoginInfo is the stock login counters.
type LoginInfo struct {
	Salt         string
	AttemptsLeft int
	LockSeconds  int // above 0 while locked
}

func loginInfoFrom(p map[string]any) LoginInfo {
	info := LoginInfo{Salt: str(p["zte_web_sault"]), AttemptsLeft: MaxAttempts}
	if n, ok := num(p["login_fail_num"]); ok {
		info.AttemptsLeft = n
	}
	lock, hasLock := num(p["login_fail_lock_lefttime"])
	switch {
	case hasLock && lock > 0:
		info.LockSeconds = lock
	case info.AttemptsLeft <= 0 && !hasLock:
		// login.js: no attempts left and no time given means the 300 s lock.
		info.LockSeconds = DefaultLockSeconds
	}
	return info
}

// LoginInfo reads the counters anonymously, as the login page polls them.
func (c *Client) LoginInfo(ctx context.Context) (LoginInfo, error) {
	res, err := c.Batch(ctx, AnonymousSession, Call{Object: "zwrt_web", Method: "web_login_info"})
	if err != nil {
		return LoginInfo{}, err
	}
	if !res[0].OK() {
		return LoginInfo{}, ErrNotRouter
	}
	info := loginInfoFrom(res[0].Payload)
	if info.Salt == "" {
		return LoginInfo{}, ErrNotRouter
	}
	return info, nil
}

// Login signs in once with password. It returns *WrongPasswordError,
// *LockedError, or a transport error; it never retries.
func (c *Client) Login(ctx context.Context, password string) error {
	info, err := c.LoginInfo(ctx)
	if err != nil {
		return err
	}
	if info.LockSeconds > 0 {
		return &LockedError{Seconds: info.LockSeconds}
	}
	login := Call{Object: "zwrt_web", Method: "web_login",
		Args: map[string]any{"password": auth.StockHash(normalize(password), info.Salt)}}
	res, err := c.Batch(ctx, AnonymousSession, login)
	if err != nil {
		return err
	}
	p := res[0].Payload
	sid := str(p["ubus_rpc_session"])
	if res[0].OK() && str(p["result"]) == "0" && sid != "" {
		c.mu.Lock()
		c.session = sid
		c.mu.Unlock()
		return nil
	}
	// Rejected: read the counters again so the user sees what is left.
	after, err := c.LoginInfo(ctx)
	if err != nil {
		return &WrongPasswordError{AttemptsLeft: -1}
	}
	if after.LockSeconds > 0 {
		return &LockedError{Seconds: after.LockSeconds}
	}
	return &WrongPasswordError{AttemptsLeft: after.AttemptsLeft}
}

// normalize mirrors the stock UTF-8 encoder, which turns CRLF into LF.
func normalize(password string) string { return strings.ReplaceAll(password, "\r\n", "\n") }

// Logout ends the admin session (best effort) so the router's single admin
// slot is free again.
func (c *Client) Logout(ctx context.Context) {
	c.mu.Lock()
	sid := c.session
	c.session = ""
	c.mu.Unlock()
	if sid == "" {
		return
	}
	_, _ = c.Batch(ctx, sid, Call{Object: "zwrt_web", Method: "web_logout"})
}

// SignedIn reports whether Login succeeded and no Logout followed.
func (c *Client) SignedIn() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.session != ""
}

// usbCall runs a zwrt_bsp.usb method with the admin session. A missing object
// or method, or a refusal, is ErrNotOffered; an ended session is
// ErrSessionExpired.
func (c *Client) usbCall(ctx context.Context, method string, args map[string]any) error {
	if !c.SignedIn() {
		return ErrSessionExpired
	}
	_, err := c.call(ctx, Call{Object: "zwrt_bsp.usb", Method: method, Args: args})
	return usbError(err)
}

// usbError maps a zwrt_bsp.usb failure: a missing object or method is
// ErrNotOffered, a refused session ErrSessionExpired.
func usbError(err error) error {
	var se *StatusError
	if errors.As(err, &se) {
		switch {
		case se.Code == rpcAccessDenied:
			return ErrSessionExpired
		case se.Status == statusMethodNotFound, se.Status == statusNotFound,
			se.Code == rpcMethodNotFound, se.Code == rpcObjectNotFound:
			return ErrNotOffered
		}
	}
	return err
}

// NormalUSBMode is the mode B02 boots in and returns to after a reboot
// (`zwrt_bsp.usb list` on the owner's router: {"mode": "user", "typec_cc":
// "cc1", "connect": 1, "usb2rj45": 0}). Setup restores what list reported;
// this is the fallback when the reply had no mode.
const NormalUSBMode = "user"

// USBMode reads the USB port's current mode (read only), e.g. "user". It is
// "" when the reply names none. ErrNotOffered means the firmware has no USB
// debugging call at all.
func (c *Client) USBMode(ctx context.Context) (string, error) {
	if !c.SignedIn() {
		return "", ErrSessionExpired
	}
	p, err := c.call(ctx, Call{Object: "zwrt_bsp.usb", Method: "list"})
	if err := usbError(err); err != nil {
		return "", err
	}
	return str(p["mode"]), nil
}

// SetUSBMode switches the USB port: "debug" turns on USB debugging (ADB);
// putting it back uses the mode USBMode read before ("user" on B02).
func (c *Client) SetUSBMode(ctx context.Context, mode string) error {
	return c.usbCall(ctx, "set", map[string]any{"mode": mode})
}

// Glance is what the router shows before anyone signs in.
type Glance struct {
	Model    string // "MU5250"
	Firmware string // "STD_PL_MU5250V1.0.0B02" or the web version's equivalent
	Login    LoginInfo
}

// ReadGlance identifies the router anonymously: the stock login page's own
// files (config.json, version), then web_login_info and the uci section the
// firmware lets the zero session read (zwrt_common_info).
func (c *Client) ReadGlance(ctx context.Context) (Glance, error) {
	info, err := c.LoginInfo(ctx)
	if err != nil {
		return Glance{}, err
	}
	g := Glance{Login: info}
	res, err := c.Batch(ctx, AnonymousSession, Call{Object: "uci", Method: "get",
		Args: map[string]any{"config": "zwrt_common_info", "section": "common_config"}})
	if err == nil && res[0].OK() {
		if values, ok := res[0].Payload["values"].(map[string]any); ok {
			g.Model = str(values["model_name"])
			g.Firmware = str(values["integrate_version"])
			if g.Firmware == "" {
				g.Firmware = str(values["wa_inner_version"])
			}
		}
	}
	if g.Model == "" {
		var cfg struct {
			DeviceModel string `json:"DEVICE_MODEL"`
		}
		if b, err := c.get(ctx, "/config.json"); err == nil && json.Unmarshal(b, &cfg) == nil {
			g.Model = cfg.DeviceModel
		}
	}
	if g.Firmware == "" {
		if b, err := c.get(ctx, "/version"); err == nil {
			g.Firmware = webVersion(string(b))
		}
	}
	return g, nil
}

// webVersion turns the stock /version file's "software_version=WEB_X" into X.
func webVersion(text string) string {
	sc := bufio.NewScanner(strings.NewReader(text))
	for sc.Scan() {
		k, v, ok := strings.Cut(strings.TrimSpace(sc.Text()), "=")
		if ok && k == "software_version" {
			return strings.TrimPrefix(strings.TrimSpace(v), "WEB_")
		}
	}
	return ""
}

// FirmwareKey is the comparable form of a firmware name: prefixes ("BD_",
// "WEB_") and underscores dropped, upper case. STD_PL_MU5250V1.0.0B02,
// BD_STDPLMU5250V1.0.0B02 and WEB_STDPLMU5250V1.0.0B02 are all
// STDPLMU5250V1.0.0B02.
func FirmwareKey(fw string) string {
	fw = strings.ToUpper(strings.TrimSpace(fw))
	for _, p := range []string{"BD_", "WEB_"} {
		fw = strings.TrimPrefix(fw, p)
	}
	return strings.ReplaceAll(fw, "_", "")
}

func (c *Client) get(ctx context.Context, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.Base+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Referer", c.Base+"/")
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: HTTP %d", path, resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 1<<20))
}

// Reachable reports whether the stock web answers at all (used while waiting
// for a reboot).
func (c *Client) Reachable(ctx context.Context) bool {
	_, err := c.LoginInfo(ctx)
	return err == nil
}

func str(v any) string {
	switch s := v.(type) {
	case string:
		return s
	case float64:
		return strconv.FormatFloat(s, 'f', -1, 64)
	}
	return ""
}

func num(v any) (int, bool) {
	switch n := v.(type) {
	case float64:
		return int(n), true
	case string:
		i, err := strconv.Atoi(strings.TrimSpace(n))
		return i, err == nil
	}
	return 0, false
}
