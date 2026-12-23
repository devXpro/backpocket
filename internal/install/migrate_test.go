package install

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/devXpro/backpocket/internal/layout"
)

// oldInstall lays out the owner's /data/homenet as it is on the router
// today, and its launcher and daemon running.
func oldInstall(f *fakeSys) map[string]string {
	state := map[string]string{
		"state.json":             `{"enabled":true,"profile":"q7rn2mxa"}` + "\n",
		"profiles.json":          `{"profiles":[{"id":"q7rn2mxa","name":"Home","created_at":"2026-12-04T10:00:00Z"}]}` + "\n",
		"profiles/q7rn2mxa.conf": "[Interface]\nPrivateKey = not-a-real-key\n",
		"profile.conf":           "[Interface]\nPrivateKey = not-a-real-key\n",
		"sessions.json":          `{"abc":"2027-01-01T00:00:00Z"}`,
		"clients.json":           `{"saved_at":"2026-12-23T10:00:00Z","clients":[{"mac":"AA:BB:CC:00:00:01","limit":{"down_kbps":5000,"up_kbps":0}}],"stations":[]}` + "\n",
		"shaper.json":            `{"accelerator_off_by_homenet":true}` + "\n",
		"CLIENTS_OFF":            "",
		"rc.local.orig":          stockLike,
	}
	for name, content := range state {
		perm := os.FileMode(0o600)
		if name == "CLIENTS_OFF" || name == "rc.local.orig" {
			perm = 0o644
		}
		write(f.t, filepath.Join(f.s.OldDir, name), content, perm)
	}
	for name, content := range map[string]string{"homenet": "binary", "homenet.prev": "old binary", "start.sh": "#!/bin/sh\n",
		"start.sh.prev": "#!/bin/sh\n", "serve.log": "lines\n", "serve.pid": "4242\n", "autodown.log": "safety timer\n"} {
		write(f.t, filepath.Join(f.s.OldDir, name), content, 0o755)
	}
	if err := os.Chmod(filepath.Join(f.s.OldDir, "profiles"), 0o700); err != nil {
		f.t.Fatal(err)
	}
	f.spawn(4100, "/bin/sh", filepath.Join(f.s.OldDir, "start.sh"))
	daemon := f.spawn(4242, filepath.Join(f.s.OldDir, "homenet"), "serve", "-profile", filepath.Join(f.s.OldDir, "profile.conf"))
	// On SIGTERM the daemon saves its counters, as the real one does.
	saved := `{"saved_at":"2026-12-23T10:05:00Z","clients":[{"mac":"AA:BB:CC:00:00:01","limit":{"down_kbps":5000,"up_kbps":0}}],"stations":[]}` + "\n"
	daemon.onTerm = func() {
		if !exists(filepath.Join(f.s.OldDir, layout.Disable)) {
			f.t.Error("the daemon was stopped before the old launcher was told not to restart it")
		}
		write(f.t, filepath.Join(f.s.OldDir, "clients.json"), saved, 0o600)
	}
	state["clients.json"] = saved
	owner, _ := ownerRCLocal(f.t)
	write(f.t, f.s.RCLocal, owner, 0o775) // the old line with its comment, as on his router
	return state
}

func TestMigrateMovesEverySetting(t *testing.T) {
	f := newFakeSys(t)
	state := oldInstall(f)
	write(t, filepath.Join(f.s.Dir, layout.Binary), "new binary", 0o755) // the installer unpacked the new build
	res, err := f.s.Migrate()
	if err != nil || !res.Migrated {
		t.Fatalf("migrate: %+v %v", res, err)
	}
	if !slices.Equal(f.signals, []string{"TERM 4100", "TERM 4242"}) {
		t.Errorf("signals %q: the launcher must go before the daemon", f.signals)
	}
	var want []string
	for name := range state {
		want = append(want, name)
	}
	slices.Sort(want)
	got := slices.Clone(res.Items)
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("items %q, want %q", res.Items, want)
	}
	if res.Items[0] != "profiles/q7rn2mxa.conf" {
		t.Errorf("the profile files must be copied before the list: %q", res.Items)
	}
	for name, content := range state {
		path := filepath.Join(f.s.Dir, name)
		if read(t, path) != content {
			t.Errorf("%s differs after the move", name)
		}
		st, _ := os.Stat(path)
		if wantPerm := map[bool]os.FileMode{true: 0o644, false: 0o600}[name == "CLIENTS_OFF" || name == "rc.local.orig"]; st.Mode().Perm() != wantPerm {
			t.Errorf("%s mode %v, want %v", name, st.Mode().Perm(), wantPerm)
		}
	}
	if st, _ := os.Stat(filepath.Join(f.s.Dir, "profiles")); st.Mode().Perm() != 0o700 {
		t.Errorf("profiles/ mode %v", st.Mode().Perm())
	}
	for _, name := range []string{"homenet", "homenet.prev", "start.sh", "start.sh.prev", "serve.log", "serve.pid", "autodown.log", layout.Disable} {
		if exists(filepath.Join(f.s.Dir, name)) {
			t.Errorf("%s must not be moved", name)
		}
	}
	if read(t, filepath.Join(f.s.Dir, layout.Binary)) != "new binary" {
		t.Error("the new binary was touched")
	}
	if exists(f.s.OldDir) {
		t.Error("the old folder is still there")
	}
	if _, stock := ownerRCLocal(t); read(t, f.s.RCLocal) != stock {
		t.Errorf("rc.local after migrate (only the old line may go):\n%s", read(t, f.s.RCLocal))
	}

	// Twice: nothing left to move, nothing changes.
	before := read(t, filepath.Join(f.s.Dir, "clients.json"))
	res, err = f.s.Migrate()
	if err != nil || res.Migrated || len(res.Items) != 0 {
		t.Errorf("second migrate: %+v %v", res, err)
	}
	if read(t, filepath.Join(f.s.Dir, "clients.json")) != before {
		t.Error("the second migrate changed the state")
	}
}

func TestMigrateCutShortIsFinishedByTheNextRun(t *testing.T) {
	f := newFakeSys(t)
	state := oldInstall(f)
	// A directory where state.json should go makes the copy fail half way.
	if err := os.MkdirAll(filepath.Join(f.s.Dir, "state.json", "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	var e *Error
	if _, err := f.s.Migrate(); !errors.As(err, &e) || e.Code != "copy_failed" {
		t.Fatalf("migrate: %v", err)
	}
	if !exists(f.s.OldDir) || exists(filepath.Join(f.s.OldDir, layout.Disable)) {
		t.Error("after a failure the old install must stay and start again at the next boot")
	}
	if !HasLegacyHook([]byte(read(t, f.s.RCLocal))) {
		t.Error("after a failure the old hook line must stay")
	}
	if err := os.RemoveAll(filepath.Join(f.s.Dir, "state.json")); err != nil {
		t.Fatal(err)
	}
	res, err := f.s.Migrate()
	if err != nil || !res.Migrated || len(res.Items) != len(state) {
		t.Fatalf("second run: %+v %v", res, err)
	}
	if read(t, filepath.Join(f.s.Dir, "state.json")) != state["state.json"] || exists(f.s.OldDir) {
		t.Error("the second run did not finish the move")
	}
}

func TestMigrateEdges(t *testing.T) {
	f := newFakeSys(t)
	if res, err := f.s.Migrate(); err != nil || res.Migrated || res.Items == nil {
		t.Errorf("without an old install: %+v %v", res, err)
	}
	oldInstall(f)
	f.spawn(5000, filepath.Join(f.s.Dir, layout.Binary), "serve", "-dir", f.s.Dir)
	var e *Error
	if _, err := f.s.Migrate(); !errors.As(err, &e) || e.Code != "backpocket_running" {
		t.Errorf("with Backpocket running: %v", err)
	}
	if len(f.signals) != 0 || exists(filepath.Join(f.s.OldDir, layout.Disable)) {
		t.Errorf("a refused migrate changed something: %q", f.signals)
	}
	f.procs[5000].alive = false
	f.procs[4242].stubborn = true // ignores SIGTERM: killed after the wait
	if _, err := f.s.Migrate(); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.signals, []string{"TERM 4100", "TERM 4242", "KILL 4242"}) {
		t.Errorf("signals %q", f.signals)
	}
}

// Review finding 9: a run cut short leaves migrate's own DISABLE behind; a
// later run that fails must still take it away, so the old install starts
// again at the next boot. The owner's own DISABLE stays.
func TestMigrateFailureAfterACutShortRunPutsTheOldInstallBack(t *testing.T) {
	for _, c := range []struct {
		name, disable string
		kept          bool
	}{
		{"a DISABLE an earlier migrate left", "migrating to /data/backpocket\n", false},
		{"the owner's DISABLE", "", true},
	} {
		f := newFakeSys(t)
		oldInstall(f)
		write(t, filepath.Join(f.s.OldDir, layout.Disable), c.disable, 0o644)
		if err := os.MkdirAll(filepath.Join(f.s.Dir, "state.json", "x"), 0o755); err != nil { // the copy fails
			t.Fatal(err)
		}
		var e *Error
		if _, err := f.s.Migrate(); !errors.As(err, &e) || e.Code != "copy_failed" {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got := exists(filepath.Join(f.s.OldDir, layout.Disable)); got != c.kept {
			t.Errorf("%s: DISABLE kept %v, want %v", c.name, got, c.kept)
		}
	}
}

// Review finding 8: migrate refuses an unusual rc.local before it stops or
// changes anything (the hook install after it would refuse anyway, and the
// old install would be gone).
func TestMigrateRefusesAnUnusualRCLocalFirst(t *testing.T) {
	f := newFakeSys(t)
	oldInstall(f)
	weird := "if [ -f /x ]; then\n" + LegacyHookLine + "\nfi\nexit 0\n"
	write(t, f.s.RCLocal, weird, 0o644)
	var e *Error
	if _, err := f.s.Migrate(); !errors.As(err, &e) || e.Code != "rclocal_unusual" {
		t.Fatalf("migrate: %v", err)
	}
	if len(f.signals) != 0 || exists(filepath.Join(f.s.OldDir, layout.Disable)) || exists(f.s.Dir) || read(t, f.s.RCLocal) != weird {
		t.Errorf("a refused migrate changed something: signals %q", f.signals)
	}
}

// Third pass, the owner's router (read over adb on 2026-12-23): the old
// install holds exactly these files, with these modes, the tunnel is on, and
// rc.local has the old line with its comment. Migrate copies the settings,
// rc.local.orig too (the owner's copy of the stock rc.local), and leaves the
// builds, the launchers, the logs (autodown.log is what the first test's
// safety timer wrote) and the pid file behind, to go with the old folder. It
// takes the old line out, so rc.local is the stock file again, and leaves the
// tunnel as it is until the reboot. Then hook install --fresh puts ours in.
func TestMigrateTheOwnersRouter(t *testing.T) {
	f := newFakeSys(t)
	owner, stock := ownerRCLocal(t)
	put := func(name, content string, perm os.FileMode) {
		t.Helper()
		path := filepath.Join(f.s.OldDir, name)
		write(t, path, content, perm)
		if err := os.Chmod(path, perm); err != nil { // as on the router, whatever the umask
			t.Fatal(err)
		}
	}
	settings := map[string]os.FileMode{"profile.conf": 0o600, "profiles/4mkkevc2.conf": 0o600, "profiles.json": 0o600,
		"state.json": 0o600, "clients.json": 0o600, "sessions.json": 0o600, "rc.local.orig": 0o775}
	content := map[string]string{
		"profile.conf":           "[Interface]\nPrivateKey = not-a-real-key\n",
		"profiles/4mkkevc2.conf": "[Interface]\nPrivateKey = not-a-real-key\n",
		"profiles.json":          `{"profiles":[{"id":"4mkkevc2","name":"Home","created_at":"2026-12-04T10:35:00Z"}]}` + "\n",
		"state.json":             `{"enabled":true,"profile":"4mkkevc2"}` + "\n",
		"clients.json":           `{"saved_at":"2026-12-23T10:00:00Z","clients":[],"stations":[]}` + "\n",
		"sessions.json":          `{"abc":"2027-01-01T00:00:00Z"}`,
		"rc.local.orig":          stock,
	}
	for name, perm := range settings {
		put(name, content[name], perm)
	}
	if err := os.Chmod(filepath.Join(f.s.OldDir, "profiles"), 0o700); err != nil {
		t.Fatal(err)
	}
	left := map[string]os.FileMode{"homenet": 0o755, "homenet.prev": 0o755, "start.sh": 0o755, "start.sh.prev": 0o755,
		"serve.log": 0o666, "serve.pid": 0o600, "autodown.log": 0o666}
	for name, perm := range left {
		put(name, name+"\n", perm)
	}
	write(t, f.s.RCLocal, owner, 0o775)
	f.spawn(4100, "/bin/sh", filepath.Join(f.s.OldDir, "start.sh"))
	f.spawn(12322, filepath.Join(f.s.OldDir, "homenet"), "serve", "-dir", f.s.OldDir)
	tunnelOn(t, f)
	if r := f.s.SelfCheck(); !r.RCLocal.LegacyHook || !r.Installs.Homenet.Present {
		t.Fatalf("selfcheck before: %+v %+v", r.RCLocal, r.Installs.Homenet)
	}
	before := len(f.r.Calls)

	res, err := f.s.Migrate()
	if err != nil || !res.Migrated {
		t.Fatalf("migrate: %+v %v", res, err)
	}
	var want []string
	for name := range settings {
		want = append(want, name)
	}
	slices.Sort(want)
	if got := slices.Sorted(slices.Values(res.Items)); !slices.Equal(got, want) {
		t.Errorf("items %q, want %q", res.Items, want)
	}
	for name, perm := range settings {
		path := filepath.Join(f.s.Dir, name)
		if st, err := os.Stat(path); err != nil || read(t, path) != content[name] || st.Mode().Perm() != perm {
			t.Errorf("%s after the move: %v", name, err)
		}
	}
	for name := range left {
		if exists(filepath.Join(f.s.Dir, name)) {
			t.Errorf("%s must stay behind", name)
		}
	}
	if exists(f.s.OldDir) || read(t, f.s.RCLocal) != stock {
		t.Errorf("old folder there %v, rc.local:\n%s", exists(f.s.OldDir), read(t, f.s.RCLocal))
	}
	for _, c := range f.r.Calls[before:] {
		if strings.HasPrefix(c, "ip ") || strings.HasPrefix(c, "iptables ") || strings.HasPrefix(c, "ip6tables ") {
			t.Errorf("migrate touched the tunnel: %q", c)
		}
	}
	if !f.r.Steering() || !f.r.KillSwitch() || !f.r.KillSwitch6() {
		t.Error("the tunnel must stay as it is until the reboot")
	}

	// Setup places the new files, then hook install --fresh: ours is in, the old line gone for good.
	if _, err := f.s.Hook("install", true); err != nil {
		t.Fatal(err)
	}
	if got := read(t, f.s.RCLocal); got != withHook(stock) {
		t.Errorf("rc.local after hook install:\n%s", got)
	}
	if r := f.s.SelfCheck(); r.RCLocal.LegacyHook || r.RCLocal.Hook != HookInstalled {
		t.Errorf("selfcheck after: %+v", r.RCLocal)
	}
}
