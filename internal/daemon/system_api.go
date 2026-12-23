package daemon

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/devXpro/backpocket/internal/auth"
	"github.com/devXpro/backpocket/internal/device"
	"github.com/devXpro/backpocket/internal/install"
	"github.com/devXpro/backpocket/internal/update"
)

// Updater is the over-the-air updater (update.Updater on the router).
type Updater interface {
	Status() update.Status
	Settings() update.Settings
	SetSettings(channel *string, autoInstall *bool) (update.Settings, error)
	Check() error                 // starts a check in the background; update.ErrBusy during an install
	Install(version string) error // starts the download and install; update.ErrNoUpdate, ErrVersionChanged, ErrBusy
}

// System is what the system endpoints need. A Daemon without one answers 404
// there, as builds before 1.0 do.
type System struct {
	Version, Commit string
	Started         time.Time
	Updater         Updater
	Device          func() device.Info // model and firmware (ubus)
	Hook            func() string      // the rc.local hook: installed | absent
	RouterUptime    func() int64       // seconds since the router booted
	// Uninstall writes STOP and removes the hook now (hookLeft: an unusual
	// rc.local keeps it); the rest comes after the answer, then the daemon exits.
	Uninstall func() (hookLeft bool, err error)
}

// SystemView is GET /api/v1/system.
type SystemView struct {
	Version       string        `json:"version"`
	Commit        string        `json:"commit"`
	Channel       string        `json:"channel"`
	AutoInstall   bool          `json:"auto_install"`
	Model         string        `json:"model"`
	Firmware      string        `json:"firmware"`
	UptimeS       int64         `json:"uptime_s"`        // Backpocket's own
	RouterUptimeS int64         `json:"router_uptime_s"` // since the router booted
	Hook          string        `json:"hook"`
	Update        update.Status `json:"update"`
}

func (d *Daemon) systemView() SystemView {
	s := d.System
	set := s.Updater.Settings()
	info := s.Device()
	return SystemView{
		Version: s.Version, Commit: s.Commit, Channel: set.Channel, AutoInstall: set.AutoInstall,
		Model: info.Model, Firmware: info.Firmware, UptimeS: int64(d.Now().Sub(s.Started) / time.Second),
		RouterUptimeS: s.RouterUptime(), Hook: s.Hook(), Update: s.Updater.Status(),
	}
}

func (d *Daemon) systemOff(w http.ResponseWriter) bool {
	if d.System == nil {
		writeError(w, http.StatusNotFound, "not_found", "not found")
		return true
	}
	return false
}

func (d *Daemon) getSystem(w http.ResponseWriter, r *http.Request) {
	if d.systemOff(w) || !d.authed(w, r) {
		return
	}
	writeJSON(w, http.StatusOK, d.systemView())
}

func (d *Daemon) checkUpdate(w http.ResponseWriter, r *http.Request) {
	if d.systemOff(w) || !d.csrfOK(w, r) || !d.authed(w, r) {
		return
	}
	if err := d.System.Updater.Check(); err != nil {
		updateError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, d.systemView())
}

// installUpdate starts the download and install of the update on offer. The
// optional {"version": "X"} makes sure it is the one the owner saw.
func (d *Daemon) installUpdate(w http.ResponseWriter, r *http.Request) {
	if d.systemOff(w) || !d.csrfOK(w, r) || !d.authed(w, r) {
		return
	}
	var req struct {
		Version string `json:"version"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxClientBody)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "bad_request", `body must be {"version": "X"} or empty`)
		return
	}
	if err := d.System.Updater.Install(req.Version); err != nil {
		updateError(w, err)
		return
	}
	d.Log.Printf("update: install started from %s", r.RemoteAddr)
	writeJSON(w, http.StatusAccepted, d.systemView())
}

func (d *Daemon) putSettings(w http.ResponseWriter, r *http.Request) {
	if d.systemOff(w) || !d.csrfOK(w, r) || !d.authed(w, r) {
		return
	}
	var req struct {
		Channel     *string `json:"channel"`
		AutoInstall *bool   `json:"auto_install"`
	}
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxClientBody)).Decode(&req)
	if err != nil || req.Channel == nil && req.AutoInstall == nil {
		writeError(w, http.StatusBadRequest, "bad_request", `body must be {"channel": "stable"|"beta", "auto_install": true|false}`)
		return
	}
	set, err := d.System.Updater.SetSettings(req.Channel, req.AutoInstall)
	if err != nil {
		updateError(w, err)
		return
	}
	d.Log.Printf("update: channel %s, auto-install %v", set.Channel, set.AutoInstall)
	writeJSON(w, http.StatusOK, d.systemView())
}

// uninstall removes Backpocket after the owner gives the admin password
// again. It answers once STOP is written and the hook is gone, or with the
// error that kept them from happening; after the answer the daemon stops,
// undoes its changes, removes its folder and exits.
func (d *Daemon) uninstall(w http.ResponseWriter, r *http.Request) {
	if d.systemOff(w) || !d.csrfOK(w, r) || !d.authed(w, r) {
		return
	}
	var req struct {
		Password string `json:"password"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&req); err != nil || req.Password == "" {
		writeError(w, http.StatusBadRequest, "password_required", "password required")
		return
	}
	if !d.checkPassword(w, r, req.Password, "uninstall") {
		return
	}
	d.Log.Printf("uninstall: requested from %s", r.RemoteAddr)
	hookLeft, err := d.System.Uninstall() // STOP and the hook removal, before any answer
	if err != nil {
		d.Log.Printf("uninstall: %v", err)
		var e *install.Error
		if errors.As(err, &e) {
			writeError(w, http.StatusInternalServerError, e.Code, e.Message)
		} else {
			writeError(w, http.StatusInternalServerError, "internal", err.Error())
		}
		return
	}
	answer := map[string]bool{"ok": true}
	if hookLeft {
		answer["hook_left"] = true
	}
	writeJSON(w, http.StatusAccepted, answer)
}

// checkPassword checks the admin password with the router's own login and
// answers the failure itself: 429 locked, 401 wrong (after 1 s), 502 when
// the check cannot run.
func (d *Daemon) checkPassword(w http.ResponseWriter, r *http.Request, password, what string) bool {
	if d.Verifier == nil {
		writeError(w, http.StatusBadGateway, "login_check_failed", "router login check failed")
		return false
	}
	err := d.Verifier.Verify(password)
	var locked auth.ErrLocked
	switch {
	case errors.As(err, &locked):
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "locked", "code": "locked", "retry_after_s": locked.Seconds})
		return false
	case errors.Is(err, auth.ErrWrongPassword):
		d.Log.Printf("%s: wrong password from %s", what, r.RemoteAddr)
		time.Sleep(time.Second)
		writeError(w, http.StatusUnauthorized, "wrong_password", "wrong password")
		return false
	case err != nil:
		d.Log.Printf("%s: %v", what, err)
		writeError(w, http.StatusBadGateway, "login_check_failed", "router login check failed")
		return false
	}
	return true
}

func updateError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, update.ErrBusy):
		writeError(w, http.StatusConflict, "busy", err.Error())
	case errors.Is(err, update.ErrNoUpdate):
		writeError(w, http.StatusConflict, "no_update", err.Error())
	case errors.Is(err, update.ErrVersionChanged):
		writeError(w, http.StatusConflict, "version_changed", err.Error())
	case errors.Is(err, update.ErrNeedsSetup):
		writeError(w, http.StatusConflict, "needs_setup", err.Error())
	case errors.Is(err, update.ErrChannel):
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
	default:
		writeError(w, http.StatusInternalServerError, "internal", err.Error())
	}
}
