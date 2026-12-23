package flow

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/devXpro/backpocket/internal/setup/adb"
	"github.com/devXpro/backpocket/internal/setup/stock"
)

// session is one operation's connection to the router: the stock admin
// session over the network and, once USB debugging is on, adb.
type session struct {
	e        *Engine
	r        *Router
	t        Target
	stock    *stock.Client
	password string // only in memory, only for this operation
	tool     adb.Tool
	serial   string
	debugOn  bool   // we switched the USB port to debugging and nothing reset it yet
	usbMode  string // the mode list reported before the switch: what restoreUSB puts back
}

// connect walks the user from the password to a router that answers over
// adb. Every way out before the end leaves the USB port as it was.
func (e *Engine) connect(ctx context.Context, op string, r *Router, t Target) (*session, error) {
	s := &session{e: e, r: r, t: t, stock: e.stockClient(t)}
	if op == "install" && !r.Tested {
		a, err := e.ask(ctx, screen{Name: "untested"}, "continue", "home")
		if err != nil {
			return nil, err
		}
		if a.Action != "continue" {
			return nil, errBack
		}
	}
	if err := s.signIn(ctx); err != nil {
		return nil, err
	}
	mode, err := s.stock.USBMode(ctx)
	if err != nil {
		if errors.Is(err, stock.ErrNotOffered) {
			return nil, s.notOffered(ctx)
		}
		return nil, fail("err.router_api", err)
	}
	if mode == "" {
		mode = stock.NormalUSBMode // the reply named no mode: B02's boot mode
	}
	s.usbMode = mode
	tool, err := e.adbTool(ctx)
	if err != nil {
		return nil, err
	}
	s.tool = tool
	a, err := e.ask(ctx, screen{Name: "cable"}, "continue", "home")
	if err != nil {
		return nil, err
	}
	if a.Action != "continue" {
		return nil, errBack
	}
	e.show(screen{Name: "connecting"}, nil)
	e.mu.Lock()
	e.adbStarted = true
	e.mu.Unlock()
	if err := tool.StartServer(ctx); err != nil {
		return nil, fail("err.adb_start", err)
	}
	before, err := tool.Snapshot(ctx)
	if err != nil {
		return nil, fail("err.adb_start", err)
	}
	if s.usbMode == "debug" {
		// USB debugging was already on before Setup (left on earlier), so the
		// router may be attached already and never appear as a new device.
		// Use it when it says it is this router; else wait for it as usual.
		// Setup didn't switch the port, so it leaves it as it found it.
		e.setBusy(true)
		if serial := s.attachedRouter(ctx, tool); serial != "" {
			s.serial = serial
			return s, nil
		}
	} else {
		if err := s.setUSB(ctx, "debug"); err != nil {
			if errors.Is(err, stock.ErrNotOffered) {
				return nil, s.notOffered(ctx)
			}
			return nil, fail("err.router_api", err)
		}
		s.debugOn = true
		e.setBusy(true)
	}
	for {
		wctx, cancel := context.WithCancel(ctx)
		e.show(screen{Name: "connecting"}, cancel)
		serial, err := tool.WaitForRouter(wctx, before, e.cfg.Timing.DeviceWait, e.cfg.Timing.Poll)
		cancel()
		if err == nil {
			s.serial = serial
			return s, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, context.Canceled) {
			s.restoreUSB(ctx)
			return nil, errBack
		}
		reason := "none"
		switch {
		case errors.Is(err, adb.ErrNoPermission):
			reason = "permission"
		case errors.Is(err, adb.ErrUnauthorized):
			reason = "unauthorized"
		case errors.Is(err, adb.ErrSeveral):
			reason = "several"
		}
		actions := []string{"retry", "cancel"}
		if e.cfg.GOOS == "windows" && reason == "none" {
			actions = []string{"retry", "driver", "cancel"}
		}
		a, aerr := e.ask(ctx, screen{Name: "no-device", Data: map[string]any{"reason": reason}}, actions...)
		if aerr != nil {
			return nil, aerr
		}
		switch a.Action {
		case "cancel":
			s.restoreUSB(ctx)
			return nil, errBack
		case "driver":
			if err := e.driverStep(ctx); err != nil {
				s.restoreUSB(ctx)
				return nil, err
			}
		}
	}
}

// signIn asks for the password until the router takes it, the user goes
// back, or the lockout shows. A password is sent only when the user
// submits it.
func (s *session) signIn(ctx context.Context) error {
	data := map[string]any{}
	if info, err := s.stock.LoginInfo(ctx); err == nil {
		data["attemptsLeft"] = info.AttemptsLeft
		if info.LockSeconds > 0 {
			data["lockSeconds"] = info.LockSeconds
		}
	}
	for {
		a, err := s.e.ask(ctx, screen{Name: "password", Data: data}, "submit", "home")
		if err != nil {
			return err
		}
		if a.Action == "home" {
			return errBack
		}
		if a.Password == "" {
			data = map[string]any{"empty": true}
			continue
		}
		s.e.show(screen{Name: "signing-in"}, nil)
		err = s.stock.Login(ctx, a.Password)
		var wrong *stock.WrongPasswordError
		var locked *stock.LockedError
		switch {
		case err == nil:
			s.password = a.Password
			return nil
		case errors.As(err, &locked):
			data = map[string]any{"lockSeconds": locked.Seconds, "attemptsLeft": 0}
		case errors.As(err, &wrong):
			data = map[string]any{"wrong": true, "attemptsLeft": wrong.AttemptsLeft}
		default:
			return fail("err.router_unreachable", err)
		}
	}
}

func (s *session) notOffered(ctx context.Context) error {
	s.stock.Logout(ctx)
	_, err := s.e.ask(ctx, screen{Name: "no-usb-debug"}, "home")
	if err != nil {
		return err
	}
	return errBack
}

// setUSB runs the stock USB call. An admin session that ended (it idles out
// after a few minutes) gets one fresh login with the password the router
// already accepted in this operation; a refusal right after that means the
// firmware won't do it.
func (s *session) setUSB(ctx context.Context, mode string) error {
	err := s.stock.SetUSBMode(ctx, mode)
	if !errors.Is(err, stock.ErrSessionExpired) {
		return err
	}
	if err := s.stock.Login(ctx, s.password); err != nil {
		return err
	}
	err = s.stock.SetUSBMode(ctx, mode)
	if errors.Is(err, stock.ErrSessionExpired) {
		return stock.ErrNotOffered
	}
	return err
}

// restoreUSB puts the USB port back into the mode list reported before the
// switch ("user" on B02): over the network first, else over adb with the
// same stock call. A reboot does the same.
func (s *session) restoreUSB(ctx context.Context) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if s.debugOn {
		mode := s.usbMode
		if mode == "" {
			mode = stock.NormalUSBMode
		}
		args, _ := json.Marshal(map[string]string{"mode": mode})
		if err := s.setUSB(ctx, mode); err == nil {
			s.debugOn = false
		} else if s.serial != "" {
			if _, err := s.ubus(ctx, "zwrt_bsp.usb", "set", string(args)); err == nil || errors.Is(err, adb.ErrLost) {
				s.debugOn = false
			}
		}
	}
	s.stock.Logout(ctx)
	s.e.setBusy(false)
}

// finish ends an operation that didn't reboot the router: USB back to
// normal, the admin session closed, the password dropped.
func (s *session) finish(ctx context.Context) {
	if s.serial != "" {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		_, _ = s.sh(cctx, "rm -rf "+stageDir)
		cancel()
	}
	s.restoreUSB(ctx)
	s.stock.Logout(context.WithoutCancel(ctx))
	s.password = ""
}

// driverStep is the one-time Windows driver step: Google's USB driver,
// pinned, added to the driver store behind the administrator prompt, then
// the Device Manager steps for the router.
func (e *Engine) driverStep(ctx context.Context) error {
	e.show(screen{Name: "driver-download", Progress: &Progress{}}, nil)
	dir, err := e.cfg.Fetcher.Get(ctx, adb.USBDriver, func(d, t int64) {
		e.update(func(st *State) { st.Progress = &Progress{Done: d, Total: t} })
	})
	if err != nil {
		return fail("err.download", err)
	}
	installed := adb.InstallDriver(ctx, adb.DriverINF(dir)) == nil
	for {
		a, err := e.ask(ctx, screen{Name: "driver", Data: map[string]any{"folder": dir, "added": installed}},
			"devmgr", "folder", "retry", "cancel")
		if err != nil {
			return err
		}
		switch a.Action {
		case "devmgr":
			if e.cfg.Desktop != nil {
				_ = e.cfg.Desktop.DeviceManager()
			}
		case "folder":
			if e.cfg.Desktop != nil {
				_ = e.cfg.Desktop.OpenFolder(dir)
			}
		case "retry":
			return nil
		default:
			return errBack
		}
	}
}

// attachedRouter looks among the devices adb already sees for this router:
// a read-only "ubus call uci get" of the same section the glance read, with
// the same model and firmware. It returns "" unless exactly one matches.
func (s *session) attachedRouter(ctx context.Context, tool adb.Tool) string {
	devs, err := tool.Devices(ctx)
	if err != nil {
		return ""
	}
	var found []string
	for _, d := range devs {
		if d.State != "device" {
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		res, err := tool.Shell(cctx, d.Serial,
			"ubus call uci get "+adb.Quote(`{"config":"zwrt_common_info","section":"common_config"}`))
		cancel()
		if err != nil || res.Code != 0 {
			continue
		}
		var v struct {
			Values map[string]any `json:"values"`
		}
		if decodeJSON(res.Out, &v) != nil {
			continue
		}
		model, _ := v.Values["model_name"].(string)
		fw, _ := v.Values["integrate_version"].(string)
		if fw == "" {
			fw, _ = v.Values["wa_inner_version"].(string)
		}
		if model == s.r.Model && stock.FirmwareKey(fw) == stock.FirmwareKey(s.r.Firmware) {
			found = append(found, d.Serial)
		}
	}
	if len(found) != 1 {
		return ""
	}
	return found[0]
}
