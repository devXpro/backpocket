package install

import (
	"encoding/json"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/devXpro/backpocket/internal/layout"
)

func TestSelfCheckOnAStockRouter(t *testing.T) {
	f := newFakeSys(t)
	write(t, f.s.RCLocal, stockLike, 0o644)
	write(t, filepath.Join(f.s.SysNet, "ifb0", "type"), "1\n", 0o644)
	r := f.s.SelfCheck()
	want := Report{
		Model: "MU5250", Firmware: "BD_STDPLMU5250V1.0.0B02", Supported: true, DataFreeMB: r.DataFreeMB,
		Tools:     Tools{TC: true, IW: true, IP: true, Ubus: true, IFB: true},
		RCLocal:   RCLocal{Present: true, Writable: true, Hook: HookAbsent},
		Conflicts: []string{}, Problems: []string{},
	}
	if r.DataFreeMB < MinFreeMB {
		t.Skipf("the test machine has only %d MB free", r.DataFreeMB)
	}
	if got, _ := json.Marshal(r); string(got) != string(mustJSON(t, want)) {
		t.Errorf("selfcheck\n got %s\nwant %s", got, mustJSON(t, want))
	}
	if len(f.r.Calls) != 0 {
		t.Errorf("selfcheck ran commands on the router: %q", f.r.Calls)
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestSelfCheckFindsInstallsAndConflicts(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	f := newFakeSys(t)
	write(t, f.s.RCLocal, withHook(stockLike)+"\n", 0o644)
	// The owner's router: the old install runs, the new one is unpacked but disabled.
	write(t, filepath.Join(f.s.OldDir, "homenet"), "binary", 0o755)
	write(t, filepath.Join(f.s.OldDir, layout.PIDFile), "4242\n", 0o644)
	f.spawn(4242, filepath.Join(f.s.OldDir, "homenet"), "serve", "-profile", filepath.Join(f.s.OldDir, "profile.conf"))
	write(t, filepath.Join(f.s.Dir, layout.Binary), "#!/bin/sh\necho '{\"version\":\"1.0.0\",\"commit\":\"abc1234\"}'\n", 0o755)
	write(t, filepath.Join(f.s.Dir, layout.Disable), "failed-boots=3 at=1766491234\n", 0o644)
	// Other add-ons: the OpenU60 agent and an SSH server on 2222.
	write(t, filepath.Join(f.s.Data, "zte-agent", "zte-agent"), "x", 0o755)
	write(t, filepath.Join(f.s.Data, "init.sh"), "x", 0o755)
	write(t, filepath.Join(f.s.Proc, "net", "tcp6"), "  sl  local_address                         remote_address                        st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n"+
		"   0: 00000000000000000000000000000000:08AE 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 1234 1 0000000000000000 100 0 0 10 0\n", 0o644)
	f.s.LookPath = func(file string) (string, error) {
		if file == "iw" {
			return "", exec.ErrNotFound
		}
		return "/usr/sbin/" + file, nil
	}
	f.s.Runner = ubusRouter{Router: f.r, model: "MU5252"}

	r := f.s.SelfCheck()
	if r.Supported || r.Model != "MU5252" {
		t.Errorf("model: %+v", r)
	}
	if want := (Install{Present: true, Running: true}); r.Installs.Homenet != want {
		t.Errorf("homenet: %+v", r.Installs.Homenet)
	}
	if want := (Install{Present: true, Version: "1.0.0", Disabled: true, Reason: "DISABLE failed-boots=3 at=1766491234"}); r.Installs.Backpocket != want {
		t.Errorf("backpocket: %+v", r.Installs.Backpocket)
	}
	if r.RCLocal.Hook != HookInstalled || r.RCLocal.LegacyHook {
		t.Errorf("rc.local: %+v", r.RCLocal)
	}
	if !slices.Equal(r.Conflicts, []string{"openu60", "init_sh", "dropbear"}) {
		t.Errorf("conflicts: %q", r.Conflicts)
	}
	if !slices.Equal(r.Problems, []string{"unsupported_model", "missing_iw", "missing_ifb"}) {
		t.Errorf("problems: %q", r.Problems)
	}
	if exists(filepath.Join(f.s.Dir, layout.Log)) {
		t.Error("selfcheck wrote a file")
	}
}

func TestSelfCheckWithoutTheBasics(t *testing.T) {
	f := newFakeSys(t)
	f.s.Data = filepath.Join(f.s.Data, "missing")
	f.s.Runner = ubusRouter{Router: f.r}
	f.spawn(77, "/usr/sbin/dropbear", "-p", "22")
	r := f.s.SelfCheck()
	for _, code := range []string{"model_unknown", "data_missing", "missing_ifb", "rclocal_missing"} {
		if !slices.Contains(r.Problems, code) {
			t.Errorf("problem %s missing: %q", code, r.Problems)
		}
	}
	if !slices.Equal(r.Conflicts, []string{"dropbear"}) {
		t.Errorf("conflicts: %q", r.Conflicts)
	}
}

func TestSelfCheckReportsAnUnusualRCLocal(t *testing.T) {
	f := newFakeSys(t)
	write(t, f.s.RCLocal, "if [ -f /x ]; then\n\texit 0\nfi\nexit 0\n", 0o644)
	r := f.s.SelfCheck()
	if !slices.Contains(r.Problems, "rclocal_unusual") || r.RCLocal.Hook != HookAbsent {
		t.Errorf("problems %q, hook %s", r.Problems, r.RCLocal.Hook)
	}
}
