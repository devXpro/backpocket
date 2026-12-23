package daemon

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/devXpro/backpocket/internal/device"
	"github.com/devXpro/backpocket/internal/install"
	"github.com/devXpro/backpocket/internal/update"
)

// fakeUpdater keeps the updater's state as the API sees it.
type fakeUpdater struct {
	status   update.Status
	settings update.Settings
	checks   int
	install  []string // versions asked for
}

func (f *fakeUpdater) Status() update.Status     { return f.status }
func (f *fakeUpdater) Settings() update.Settings { return f.settings }

func (f *fakeUpdater) SetSettings(channel *string, auto *bool) (update.Settings, error) {
	if channel != nil {
		if *channel != update.Stable && *channel != update.Beta {
			return f.settings, update.ErrChannel
		}
		f.settings.Channel = *channel
	}
	if auto != nil {
		f.settings.AutoInstall = *auto
	}
	return f.settings, nil
}

func (f *fakeUpdater) Check() error {
	if f.status.State == update.StateDownloading || f.status.State == update.StateInstalling {
		return update.ErrBusy
	}
	f.checks++
	f.status.State = update.StateChecking
	return nil
}

func (f *fakeUpdater) Install(version string) error {
	switch {
	case f.status.State == update.StateDownloading || f.status.State == update.StateInstalling:
		return update.ErrBusy
	case f.status.Available == nil:
		return update.ErrNoUpdate
	case version != "" && version != f.status.Available.Version:
		return update.ErrVersionChanged
	case f.status.Available.NeedsSetup:
		return update.ErrNeedsSetup
	}
	f.install = append(f.install, version)
	f.status.State = update.StateDownloading
	return nil
}

func withSystem(t *testing.T) (*env, *fakeUpdater, *int) {
	t.Helper()
	e := newEnv(t)
	u := &fakeUpdater{settings: update.Settings{Channel: update.Stable}, status: update.Status{State: update.StateIdle}}
	removed := 0
	e.d.System = &System{
		Version: "1.0.0", Commit: "abc1234", Started: now.Add(-90 * time.Second), Updater: u,
		Device:       func() device.Info { return device.Info{Model: "MU5250", Firmware: "BD_STDPLMU5250V1.0.0B02"} },
		Hook:         func() string { return "installed" },
		RouterUptime: func() int64 { return 3600 },
		Uninstall:    func() (bool, error) { removed++; return false, nil },
	}
	return e, u, &removed
}

func (e *env) system() SystemView {
	e.t.Helper()
	rec := e.do(req{method: http.MethodGet, path: "/api/v1/system"})
	var v SystemView
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &v) != nil {
		e.t.Fatalf("system: %d %s", rec.Code, rec.Body)
	}
	return v
}

func TestSystemView(t *testing.T) {
	e, u, _ := withSystem(t)
	u.status = update.Status{State: update.StateRolledBack, RolledBackFrom: "1.0.1", CheckedAt: "2026-12-23T10:00:00Z",
		Last: &update.Event{Kind: update.EventRolledBack, Version: "1.0.1", From: "1.0.0", At: "2026-12-23T11:00:00Z"}}
	rec := e.do(req{method: http.MethodGet, path: "/api/v1/system"})
	want := `{"version":"1.0.0","commit":"abc1234","channel":"stable","auto_install":false,"model":"MU5250",` +
		`"firmware":"BD_STDPLMU5250V1.0.0B02","uptime_s":90,"router_uptime_s":3600,"hook":"installed",` +
		`"update":{"state":"rolled_back","checked_at":"2026-12-23T10:00:00Z","rolled_back_from":"1.0.1",` +
		`"last":{"kind":"rolled_back","version":"1.0.1","from":"1.0.0","at":"2026-12-23T11:00:00Z"}}}`
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != want {
		t.Errorf("system:\n got %d %s\nwant %s", rec.Code, rec.Body, want)
	}
	wantError(t, e.do(req{method: http.MethodGet, path: "/api/v1/system", noCookie: true}), http.StatusUnauthorized, "login_required")
	wantError(t, e.do(req{method: http.MethodGet, path: "/api/v1/system", host: "evil.example:9191"}), http.StatusMisdirectedRequest, "unknown_host")

	old := newEnv(t) // a build without the system part, as the app and the installer meet older routers
	wantError(t, old.do(req{method: http.MethodGet, path: "/api/v1/system"}), http.StatusNotFound, "not_found")
	wantError(t, old.json(http.MethodPost, "/api/v1/system/update/check", map[string]any{}), http.StatusNotFound, "not_found")
}

func TestSystemUpdates(t *testing.T) {
	e, u, _ := withSystem(t)
	for _, path := range []string{"/api/v1/system/update/check", "/api/v1/system/update/install", "/api/v1/system/uninstall"} {
		wantError(t, e.do(req{method: http.MethodPost, path: path, body: strings.NewReader("{}"), noCSRF: true}), http.StatusForbidden, "missing_header")
		wantError(t, e.do(req{method: http.MethodPost, path: path, body: strings.NewReader("{}"), noCookie: true}), http.StatusUnauthorized, "login_required")
	}
	wantError(t, e.do(req{method: http.MethodPut, path: "/api/v1/system/settings", body: strings.NewReader(`{"channel":"beta"}`), noCSRF: true}),
		http.StatusForbidden, "missing_header")
	if u.checks != 0 || u.settings.Channel != update.Stable {
		t.Fatal("a refused request changed something")
	}

	wantError(t, e.json(http.MethodPost, "/api/v1/system/update/install", map[string]any{}), http.StatusConflict, "no_update")
	rec := e.do(req{method: http.MethodPost, path: "/api/v1/system/update/check"}) // no body at all is fine
	var v SystemView
	if rec.Code != http.StatusAccepted || json.Unmarshal(rec.Body.Bytes(), &v) != nil || v.Update.State != update.StateChecking || u.checks != 1 {
		t.Errorf("check: %d %s", rec.Code, rec.Body)
	}
	u.status = update.Status{State: update.StateAvailable, Available: &update.Release{Version: "1.0.1", Size: 7864504,
		NotesURL: "https://github.com/devXpro/backpocket/releases/tag/v1.0.1"}}
	wantError(t, e.json(http.MethodPost, "/api/v1/system/update/install", map[string]string{"version": "1.0.2"}), http.StatusConflict, "version_changed")
	wantError(t, e.do(req{method: http.MethodPost, path: "/api/v1/system/update/install", body: strings.NewReader("{")}), http.StatusBadRequest, "bad_request")
	if rec := e.json(http.MethodPost, "/api/v1/system/update/install", map[string]string{"version": "1.0.1"}); rec.Code != http.StatusAccepted {
		t.Errorf("install: %d %s", rec.Code, rec.Body)
	}
	if rec := e.do(req{method: http.MethodPost, path: "/api/v1/system/update/install"}); rec.Code != http.StatusConflict {
		t.Errorf("a second install while downloading: %d", rec.Code)
	}
	wantError(t, e.do(req{method: http.MethodPost, path: "/api/v1/system/update/check"}), http.StatusConflict, "busy")
	// An update that changes the launcher is only for Backpocket Setup.
	saved := u.status
	u.status = update.Status{State: update.StateNeedsSetup, Reason: update.ErrNeedsSetup.Error(),
		Available: &update.Release{Version: "1.0.2", Size: 1, NotesURL: "https://x", NeedsSetup: true}}
	wantError(t, e.json(http.MethodPost, "/api/v1/system/update/install", map[string]string{"version": "1.0.2"}), http.StatusConflict, "needs_setup")
	if v := e.system(); v.Update.State != "needs_setup" || !v.Update.Available.NeedsSetup {
		t.Errorf("needs_setup in the system view: %+v", v.Update)
	}
	u.status = saved
	if len(u.install) != 1 || u.install[0] != "1.0.1" {
		t.Errorf("installs %q", u.install)
	}

	// Settings, with the old header too (app 1.0.6 sends it everywhere).
	rec = e.do(req{method: http.MethodPut, path: "/api/v1/system/settings", body: strings.NewReader(`{"channel":"beta","auto_install":true}`), header: "X-Homenet"})
	if rec.Code != http.StatusOK || e.system().Channel != update.Beta || !e.system().AutoInstall {
		t.Errorf("settings: %d %s", rec.Code, rec.Body)
	}
	for _, body := range []string{`{}`, `{"channel":"nightly"}`, `{"auto_install":"yes"}`, `not json`} {
		wantError(t, e.do(req{method: http.MethodPut, path: "/api/v1/system/settings", body: strings.NewReader(body)}), http.StatusBadRequest, "bad_request")
	}
	if s := e.system(); s.Channel != update.Beta || !s.AutoInstall {
		t.Errorf("a refused change changed the settings: %+v", s)
	}
}

func TestSystemUninstallAsksForThePasswordAgain(t *testing.T) {
	e, _, removed := withSystem(t)
	wantError(t, e.json(http.MethodPost, "/api/v1/system/uninstall", map[string]string{}), http.StatusBadRequest, "password_required")
	wantError(t, e.json(http.MethodPost, "/api/v1/system/uninstall", map[string]string{"password": "nope"}), http.StatusUnauthorized, "wrong_password")
	e.d.Verifier = fakeVerifier{locked: true}
	rec := e.json(http.MethodPost, "/api/v1/system/uninstall", map[string]string{"password": "s3cret"})
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), `"retry_after_s":120`) {
		t.Errorf("locked: %d %s", rec.Code, rec.Body)
	}
	if *removed != 0 {
		t.Fatal("uninstall ran without the right password")
	}
	e.d.Verifier = fakeVerifier{}
	if rec := e.json(http.MethodPost, "/api/v1/system/uninstall", map[string]string{"password": "s3cret"}); rec.Code != http.StatusAccepted || *removed != 1 || strings.TrimSpace(rec.Body.String()) != `{"ok":true}` {
		t.Errorf("uninstall: %d %s, removed %d", rec.Code, rec.Body, *removed)
	}
	if strings.Contains(e.logs.String(), "s3cret") {
		t.Error("the password reached the log")
	}
	// Review finding 10: the page hears about a failure instead of a 202 before the work.
	e.d.System.Uninstall = func() (bool, error) {
		return false, &install.Error{Code: "rclocal_write_failed", Message: "read-only file system"}
	}
	wantError(t, e.json(http.MethodPost, "/api/v1/system/uninstall", map[string]string{"password": "s3cret"}), http.StatusInternalServerError, "rclocal_write_failed")
	e.d.System.Uninstall = func() (bool, error) { return false, &install.Error{Code: "stop_failed", Message: "no room for STOP"} }
	wantError(t, e.json(http.MethodPost, "/api/v1/system/uninstall", map[string]string{"password": "s3cret"}), http.StatusInternalServerError, "stop_failed")
	// Review 2, finding 8: an unusual rc.local keeps its line, and the answer says so.
	e.d.System.Uninstall = func() (bool, error) { return true, nil }
	if rec := e.json(http.MethodPost, "/api/v1/system/uninstall", map[string]string{"password": "s3cret"}); rec.Code != http.StatusAccepted || strings.TrimSpace(rec.Body.String()) != `{"hook_left":true,"ok":true}` {
		t.Errorf("hook left: %d %s", rec.Code, rec.Body)
	}
}

func TestPageHasTheSystemSection(t *testing.T) {
	e := newEnv(t)
	rec := e.do(req{method: http.MethodGet, path: "/", noCookie: true})
	page := rec.Body.String()
	for _, want := range []string{">System<", "Check for Updates", "Remove Backpocket", `fetch("/api/v1/system"`,
		`"/api/v1/system/update/install"`, `"/api/v1/system/settings"`, `"/api/v1/system/uninstall"`, "full system rights", ".hook_left"} {
		if !strings.Contains(page, want) {
			t.Errorf("the page lacks %q", want)
		}
	}
	if strings.Contains(page, "X-Homenet") || !strings.Contains(page, `"X-Backpocket": "1"`) {
		t.Error("the page must send only the new header")
	}
	// The owner's rule: no "root" in a headline.
	headline := regexp.MustCompile(`(?i)<(h1|div class="section[^"]*"|div class="head"><span|div class="state")[^>]*>[^<]*root`)
	if m := headline.FindString(page); m != "" {
		t.Errorf("a headline says root: %q", m)
	}
}
