package install

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devXpro/backpocket/internal/layout"
)

// run calls Main and checks the contract every command keeps: exactly one
// line of output, one JSON object.
func run(t *testing.T, s System, args ...string) (int, map[string]any) {
	t.Helper()
	var out bytes.Buffer
	code := Main(args, s, &out)
	text := out.String()
	if strings.Count(text, "\n") != 1 || !strings.HasSuffix(text, "\n") {
		t.Fatalf("%v: output must be one line: %q", args, text)
	}
	var v map[string]any
	if err := json.Unmarshal(out.Bytes(), &v); err != nil {
		t.Fatalf("%v: not one JSON object: %q", args, text)
	}
	return code, v
}

func TestCommandContract(t *testing.T) {
	f := newFakeSys(t)
	write(t, f.s.RCLocal, stockLike, 0o644)
	write(t, filepath.Join(f.s.Dir, layout.Binary), "binary", 0o755)

	code, v := run(t, f.s, "version")
	if code != 0 || v["version"] != "dev" || len(v) != 2 {
		t.Errorf("version: %d %v", code, v)
	}
	if _, ok := v["commit"].(string); !ok {
		t.Errorf("version without a commit string: %v", v)
	}
	if code, v := run(t, f.s, "selftest"); code != 0 || v["ok"] != true {
		t.Errorf("selftest: %d %v", code, v)
	}
	code, v = run(t, f.s, "selfcheck")
	for _, key := range []string{"model", "firmware", "supported", "data_free_mb", "tools", "rc_local", "installs", "conflicts", "problems"} {
		if _, ok := v[key]; !ok || code != 0 {
			t.Errorf("selfcheck: %d, no %q in %v", code, key, v)
		}
	}
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"hook", "status"}, `{"changed":false,"hook":"absent"}`},
		{[]string{"hook", "install"}, `{"changed":true,"hook":"installed"}`},
		{[]string{"hook", "install"}, `{"changed":false,"hook":"installed"}`},
		{[]string{"hook", "install", "--fresh"}, `{"changed":false,"hook":"installed"}`},
		{[]string{"hook", "remove"}, `{"changed":true,"hook":"absent"}`},
		{[]string{"migrate"}, `{"items":[],"migrated":false}`},
		{[]string{"uninstall"}, `{"removed":["` + f.s.Dir + `"]}`},
	} {
		code, v := run(t, f.s, c.args...)
		if got, _ := json.Marshal(v); code != 0 || string(got) != c.want {
			t.Errorf("%v: %d %s, want %s", c.args, code, got, c.want)
		}
	}
	for _, c := range []struct {
		args []string
		exit int
		code string
	}{
		{nil, 2, "usage"},
		{[]string{"hook"}, 2, "usage"},
		{[]string{"hook", "frob"}, 2, "usage"},
		{[]string{"hook", "install", "--frsh"}, 2, "usage"},
		{[]string{"hook", "remove", "--fresh"}, 2, "usage"},
		{[]string{"hook", "install", "--fresh", "x"}, 2, "usage"},
		{[]string{"version", "extra"}, 2, "usage"},
		{[]string{"frob"}, 2, "usage"},
		{[]string{"hook", "install"}, 1, "rclocal_missing"}, // rc.local went with... nothing: see below
	} {
		if c.code == "rclocal_missing" {
			f.s.RCLocal = filepath.Join(t.TempDir(), "rc.local")
		}
		code, v := run(t, f.s, c.args...)
		if code != c.exit || v["error"] != c.code || v["message"] == "" || len(v) != 2 {
			t.Errorf("%v: %d %v, want exit %d and code %s", c.args, code, v, c.exit, c.code)
		}
	}
}

func TestCommandContractRefusesAnUnusualRCLocal(t *testing.T) {
	f := newFakeSys(t)
	weird := "if [ -f /x ]; then\n\texit 0\nfi\nexit 0\n"
	write(t, f.s.RCLocal, weird, 0o644)
	for _, args := range [][]string{{"hook", "install"}, {"hook", "remove"}} {
		code, v := run(t, f.s, args...)
		if code != 1 || v["error"] != "rclocal_unusual" || v["message"] == "" {
			t.Errorf("%v: %d %v", args, code, v)
		}
	}
	if code, v := run(t, f.s, "hook", "status"); code != 0 || v["hook"] != "absent" {
		t.Errorf("status: %d %v", code, v)
	}
	if read(t, f.s.RCLocal) != weird {
		t.Error("rc.local changed")
	}
}
