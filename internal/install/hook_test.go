package install

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/devXpro/backpocket/internal/layout"
)

// stockLike has the shape of the U60 Pro's stock /etc/rc.local (B02): a
// comment header, a shebang that is not on the first line, C-style comment
// lines, tab and space indents, lines with trailing spaces, an indented
// background job, a blank line, and the final "exit 0" with a newline. Set
// BACKPOCKET_STOCK_RCLOCAL to a copy of the real file to test that one too.
const stockLike = "# Put your custom commands here that should be executed once\n" +
	"# the system init finished. By default this file does nothing.\n" +
	"\n" +
	"#!/bin/sh\n" +
	"\n" +
	"/*add by bsp for user mode flash protect begin*/\n" +
	"# Started by AICoder, pid:r7d17f86f435992140960a6c0096f6100935844b \n" +
	"if [ x`cat /sys/class/android_usb/android0/usb_op` != x\"1\" ]; then\n" +
	"\tif [ -f /tmp/fota_install_processing ]; then\n" +
	"\t\techo \"[Flash Protect]User mode,Fota flag exist!\" > /dev/kmsg\n" +
	"\telse\n" +
	"\t\techo \"[Flash Protect]User mode,Flash Protect On!\" > /dev/kmsg\n" +
	"\tfi\n" +
	"else\n" +
	"    echo \"[Flash Protect]Not User mode,Flash Protect Off!\" > /dev/kmsg\n" +
	"fi\n" +
	"# Ended by AICoder, pid:r7d17f86f435992140960a6c0096f6100935844b \n" +
	"/*add by bsp for user mode flash protect end*/\n" +
	"\n" +
	"if [ -f /etc/config/zwrt_bsp_test ]; then\n" +
	"\t\t\tsh /sbin/zte_ddr/ddr_test.sh &\n" +
	"fi\n" +
	"\n" +
	"exit 0\n"

// ownerLegacyLine is the old install's line as it is in the owner's rc.local
// (on his router, read over adb on 2026-12-23): the stock B02 file with this
// line right before the final "exit 0". testdata/rc.local.homenet-tail holds
// the file's real last lines.
const ownerLegacyLine = LegacyHookLine + " # homenet autostart"

// ownerRCLocal returns the owner's rc.local (the stock-like body over the
// real tail) and the same file without the old line, which is the stock file
// again.
func ownerRCLocal(t *testing.T) (owner, stock string) {
	t.Helper()
	tail, err := os.ReadFile(filepath.Join("testdata", "rc.local.homenet-tail"))
	if err != nil {
		t.Fatal(err)
	}
	body := strings.TrimSuffix(stockLike, "\nexit 0\n")
	return body + string(tail), body + strings.Replace(string(tail), ownerLegacyLine+"\n", "", 1)
}

func stockFiles(t *testing.T) map[string][]byte {
	files := map[string][]byte{"stock-like": []byte(stockLike)}
	if p := os.Getenv("BACKPOCKET_STOCK_RCLOCAL"); p != "" {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		files["stock"] = b
	}
	return files
}

// withHook puts the hook line before the final "exit 0" line (the expected
// result, built by hand).
func withHook(rc string) string {
	return strings.TrimSuffix(rc, "exit 0\n") + HookLine + "\nexit 0\n"
}

func mustAdd(t *testing.T, rc []byte) []byte {
	t.Helper()
	got, err := AddHook(rc)
	if err != nil {
		t.Fatalf("install on %q: %v", rc, err)
	}
	return got
}

func mustRemove(t *testing.T, rc []byte) []byte {
	t.Helper()
	got, err := RemoveHooks(rc)
	if err != nil {
		t.Fatalf("remove on %q: %v", rc, err)
	}
	return got
}

func TestHookOnTheStockFile(t *testing.T) {
	for name, rc := range stockFiles(t) {
		if !RCLocalUsual(rc) {
			t.Fatalf("%s: the stock file must be one Backpocket edits", name)
		}
		got := mustAdd(t, rc)
		if want := withHook(string(rc)); string(got) != want {
			t.Errorf("%s: install gave\n%s", name, got)
		}
		if HookState(rc) != HookAbsent || HookState(got) != HookInstalled {
			t.Errorf("%s: states %s -> %s", name, HookState(rc), HookState(got))
		}
		if again := mustAdd(t, got); !bytes.Equal(again, got) {
			t.Errorf("%s: a second install changed the file", name)
		}
		if back := mustRemove(t, got); !bytes.Equal(back, rc) {
			t.Errorf("%s: remove did not give the original back:\n%s", name, back)
		}
		if again := mustRemove(t, rc); !bytes.Equal(again, rc) {
			t.Errorf("%s: removing an absent hook changed the file", name)
		}
	}
}

func TestHookReplacesTheLegacyLine(t *testing.T) {
	old := withHook(stockLike)
	old = strings.Replace(old, HookLine, LegacyHookLine, 1) // the owner's router today
	if !HasLegacyHook([]byte(old)) || HookState([]byte(old)) != HookAbsent {
		t.Fatal("the legacy line is not recognised")
	}
	got := mustAdd(t, []byte(old))
	if string(got) != withHook(stockLike) || HasLegacyHook(got) {
		t.Errorf("install over the legacy line:\n%s", got)
	}
	// The legacy line with an indent and both lines twice, all at top level: all of them go, ours comes back once.
	messy := "  " + LegacyHookLine + "\n" + HookLine + "\n" + stockLike[:len(stockLike)-len("exit 0\n")] + HookLine + "\nexit 0\n"
	if got := mustAdd(t, []byte(messy)); string(got) != withHook(stockLike) {
		t.Errorf("messy file:\n%s", got)
	}
	if got := mustRemove(t, []byte(messy)); string(got) != stockLike {
		t.Errorf("remove from the messy file:\n%s", got)
	}
}

func TestHookWithoutExit(t *testing.T) {
	for _, c := range []struct{ name, rc, want string }{
		{"no exit", "echo one\necho two\n", "echo one\necho two\n" + HookLine + "\n"},
		{"no newline at the end", "echo one\necho two", "echo one\necho two\n" + HookLine + "\n"},
		{"empty", "", HookLine + "\n"},
		{"windows line ends", "echo one\r\nexit 0\r\n", "echo one\r\n" + HookLine + "\r\nexit 0\r\n"},
		{"exit without newline", "echo one\nexit 0", "echo one\n" + HookLine + "\nexit 0"},
		{"spaces after the exit", "echo one\nexit 0  \n\n# end\n", "echo one\n" + HookLine + "\nexit 0  \n\n# end\n"},
		{"blocks before the exit", "if [ -f /x ]; then\n\techo x\nfi\nfor i in 1 2; do echo $i; done\nexit 0\n",
			"if [ -f /x ]; then\n\techo x\nfi\nfor i in 1 2; do echo $i; done\n" + HookLine + "\nexit 0\n"},
	} {
		got := mustAdd(t, []byte(c.rc))
		if string(got) != c.want || HookState(got) != HookInstalled {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
		if again := mustAdd(t, got); !bytes.Equal(again, got) {
			t.Errorf("%s: not idempotent", c.name)
		}
	}
}

// Review finding 8: anything but a final top-level "exit 0" (or no exit at
// all), with Backpocket's lines standing alone at top level, is refused and
// left exactly as it is.
func TestHookRefusesUnusualFiles(t *testing.T) {
	for name, rc := range map[string]string{
		"an indented final exit":       "echo one\n  exit 0\n",
		"exit in an if body":           "if [ -f /x ]; then\n\texit 0\nfi\nexit 0\n",
		"exit in a function":           "stop() {\n\texit 1\n}\nexit 0\n",
		"exit in a one-line if":        "[ -f /x ] && exit 0\nexit 0\n",
		"two exits":                    "a\nexit 0\nb\nexit 0\n",
		"code after the final exit":    "a\nexit 0\n" + HookLine + "\n",
		"another exit code":            "a\nexit 1\n",
		"a comment after the exit":     "a\nexit 0 # done\n",
		"a heredoc":                    "cat <<EOF >/tmp/x\nexit 0\nEOF\nexit 0\n",
		"the legacy line inside an if": "if [ -f /y ]; then\n" + LegacyHookLine + "\nfi\nexit 0\n",
		"our line inside an if":        "if [ -f /y ]; then\n\t" + HookLine + "\nfi\nexit 0\n",
		"our line in a function":       "start() {\n" + HookLine + "\n}\nstart\nexit 0\n",
		"an unclosed if":               "if [ -f /x ]; then\n\techo x\nexit 0\n",
		"a string over two lines":      "echo \"one\ntwo\"\nexit 0\n",
		"a line that goes on":          "echo one \\\n  two\nexit 0\n",
	} {
		if RCLocalUsual([]byte(rc)) {
			t.Errorf("%s: taken as usual", name)
			continue
		}
		for action, f := range map[string]func([]byte) ([]byte, error){"install": AddHook, "remove": RemoveHooks} {
			var e *Error
			if got, err := f([]byte(rc)); !errors.As(err, &e) || e.Code != "rclocal_unusual" || got != nil {
				t.Errorf("%s: %s gave %q, %v", name, action, got, err)
			}
		}
		if HookState([]byte(rc)) != HookAbsent {
			t.Errorf("%s: an unusual file must read as absent", name)
		}
	}
	// Through the command: refused, the file untouched, nothing cleared.
	s := fsRoot(t)
	weird := "if [ -f /x ]; then\n\texit 0\nfi\nexit 0\n"
	write(t, s.RCLocal, weird, 0o644)
	write(t, filepath.Join(s.Dir, layout.Disable), "x\n", 0o644)
	var e *Error
	for _, action := range []string{"install", "remove"} {
		if _, err := s.Hook(action, false); !errors.As(err, &e) || e.Code != "rclocal_unusual" {
			t.Errorf("hook %s: %v", action, err)
		}
	}
	if read(t, s.RCLocal) != weird || !exists(filepath.Join(s.Dir, layout.Disable)) || exists(filepath.Join(s.Dir, layout.RCLocalBackup)) {
		t.Error("a refused hook command changed something")
	}
	if res, err := s.Hook("status", false); err != nil || res.Hook != HookAbsent {
		t.Errorf("status: %+v %v", res, err)
	}
}

// fsRoot is a router folder tree in a temp dir.
func fsRoot(t *testing.T) System {
	t.Helper()
	root := t.TempDir()
	s := System{
		Dir: filepath.Join(root, "data", "backpocket"), OldDir: filepath.Join(root, "data", "homenet"),
		Data: filepath.Join(root, "data"), RCLocal: filepath.Join(root, "etc", "rc.local"),
		Proc: filepath.Join(root, "proc"), SysNet: filepath.Join(root, "sys", "class", "net"),
	}
	for _, d := range []string{s.Data, filepath.Dir(s.RCLocal), s.Proc, s.SysNet} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func write(t *testing.T, path, content string, perm os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), perm); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestHookCommand(t *testing.T) {
	s := fsRoot(t)
	write(t, s.RCLocal, stockLike, 0o755)
	if err := os.MkdirAll(s.Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	res, err := s.Hook("status", false)
	if err != nil || res != (HookResult{Hook: HookAbsent}) {
		t.Fatalf("status: %+v %v", res, err)
	}
	res, err = s.Hook("install", false)
	if err != nil || res != (HookResult{Hook: HookInstalled, Changed: true}) {
		t.Fatalf("install: %+v %v", res, err)
	}
	if got := read(t, s.RCLocal); got != withHook(stockLike) {
		t.Errorf("rc.local after install:\n%s", got)
	}
	if st, _ := os.Stat(s.RCLocal); st.Mode().Perm() != 0o755 {
		t.Errorf("rc.local mode %v, want 0755 as before", st.Mode().Perm())
	}
	if got := read(t, filepath.Join(s.Dir, layout.RCLocalBackup)); got != stockLike {
		t.Error("the backup must hold rc.local as it was")
	}
	if entries, _ := os.ReadDir(filepath.Dir(s.RCLocal)); len(entries) != 1 {
		t.Errorf("temporary files left in /etc: %v", entries)
	}
	if res, err := s.Hook("install", false); err != nil || res != (HookResult{Hook: HookInstalled}) {
		t.Errorf("second install: %+v %v", res, err)
	}
	// Install also clears what keeps Backpocket from starting. An update's leftovers stay, so a pending update keeps
	// its way back (Repair without new files); install --fresh, after Setup placed new files, clears them as well: a
	// reinstall over an unconfirmed update must not be rolled back to that update's .prev (review findings 13, and
	// 7 of the second pass).
	blockers := []string{layout.Disable, layout.Stop, layout.FailedBoots, layout.BootFailed, layout.SlowStart}
	leftovers := []string{layout.PendingUpdate, layout.PendingFails, layout.RolledBack, layout.Binary + layout.Prev, layout.Launcher + layout.Prev}
	for _, fresh := range []bool{false, true} {
		for _, name := range append(slices.Clone(blockers), leftovers...) {
			write(t, filepath.Join(s.Dir, name), "x\n", 0o644)
		}
		if res, err := s.Hook("install", fresh); err != nil || res != (HookResult{Hook: HookInstalled, Changed: true}) {
			t.Errorf("install (fresh %v) over DISABLE: %+v %v", fresh, res, err)
		}
		for _, name := range blockers {
			if exists(filepath.Join(s.Dir, name)) {
				t.Errorf("%s left after install (fresh %v)", name, fresh)
			}
		}
		for _, name := range leftovers {
			if exists(filepath.Join(s.Dir, name)) != !fresh {
				t.Errorf("%s after install (fresh %v): there %v", name, fresh, exists(filepath.Join(s.Dir, name)))
			}
		}
	}
	for _, action := range []string{"remove", "status"} {
		var e *Error
		if _, err := s.Hook(action, true); !errors.As(err, &e) || e.Code != "usage" {
			t.Errorf("%s --fresh: %v", action, err)
		}
	}
	if res, err := s.Hook("remove", false); err != nil || res != (HookResult{Hook: HookAbsent, Changed: true}) {
		t.Errorf("remove: %+v %v", res, err)
	}
	if got := read(t, s.RCLocal); got != stockLike {
		t.Errorf("rc.local after remove:\n%s", got)
	}
	if res, err := s.Hook("remove", false); err != nil || res != (HookResult{Hook: HookAbsent}) {
		t.Errorf("second remove: %+v %v", res, err)
	}
	var e *Error
	if _, err := s.Hook("frob", false); !errors.As(err, &e) || e.Code != "usage" {
		t.Errorf("unknown action: %v", err)
	}
}

// Third pass, from the owner's router: a hook line may end in a comment,
// whitespace and then "#". The command part must be exact, and nothing else
// after it counts.
func TestHookLinesMayEndInAComment(t *testing.T) {
	for _, c := range []struct {
		text         string
		legacy, ours bool
	}{
		{ownerLegacyLine, true, false},
		{LegacyHookLine, true, false},
		{"\t" + LegacyHookLine + "\t#", true, false},
		{hookCommand, false, true},
		{HookLine, false, true},
		{hookCommand + "  # started by hand", false, true},
		{LegacyHookLine + "# no space", false, false},
		{LegacyHookLine + " && echo hi", false, false},
		{LegacyHookLine + " ; # x", false, false},
		{LegacyHookLine + "x", false, false},
		{"# " + LegacyHookLine, false, false},
		{strings.Replace(LegacyHookLine, " && ", " || ", 1), false, false},
		{strings.Replace(hookCommand, "2>&1", "2>/dev/null", 1) + " # backpocket", false, false},
	} {
		l := line{text: c.text}
		if runs(l, LegacyHookLine) != c.legacy || runs(l, hookCommand) != c.ours {
			t.Errorf("%q: legacy %v, ours %v", c.text, runs(l, LegacyHookLine), runs(l, hookCommand))
		}
	}
	// Our line with another comment is ours: installed, kept as it is by install, gone after remove.
	mine := strings.Replace(stockLike, "exit 0\n", hookCommand+" # started by hand\nexit 0\n", 1)
	if HookState([]byte(mine)) != HookInstalled || string(mustAdd(t, []byte(mine))) != mine || string(mustRemove(t, []byte(mine))) != stockLike {
		t.Errorf("our line with another comment: %s", HookState([]byte(mine)))
	}
}

// Third pass: the owner's rc.local has the old line with its comment, which
// the exact match missed (selfcheck saw no legacy hook, and migrate and hook
// install left the line behind). Install now puts ours in its place, remove
// and migrate give the stock file back byte for byte, and selfcheck sees the
// old line.
func TestTheOwnersRCLocal(t *testing.T) {
	owner, stock := ownerRCLocal(t)
	cases := map[string][2]string{"stock-like": {owner, stock}}
	if p := os.Getenv("BACKPOCKET_STOCK_RCLOCAL"); p != "" {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		real := strings.TrimSuffix(string(b), "exit 0\n") + ownerLegacyLine + "\nexit 0\n" // line 40, as it was installed
		tail, err := os.ReadFile(filepath.Join("testdata", "rc.local.homenet-tail"))
		if err != nil || !strings.HasSuffix(real, string(tail)) {
			t.Fatalf("testdata/rc.local.homenet-tail is not the end of the owner's file (%v)", err)
		}
		cases["stock"] = [2]string{real, string(b)}
	}
	for name, c := range cases {
		owner, stock := []byte(c[0]), c[1]
		if !RCLocalUsual(owner) || !HasLegacyHook(owner) || HookState(owner) != HookAbsent {
			t.Errorf("%s: usual %v, legacy %v, hook %s", name, RCLocalUsual(owner), HasLegacyHook(owner), HookState(owner))
		}
		if got := string(mustAdd(t, owner)); got != withHook(stock) {
			t.Errorf("%s: install:\n%s", name, got)
		}
		if got := string(mustRemove(t, owner)); got != stock {
			t.Errorf("%s: remove:\n%s", name, got)
		}
		if got, err := removeLegacyHook(owner); err != nil || string(got) != stock {
			t.Errorf("%s: migrate's removal: %v\n%s", name, err, got)
		}
	}
	f := newFakeSys(t)
	write(t, f.s.RCLocal, owner, 0o775)
	if r := f.s.SelfCheck(); !r.RCLocal.LegacyHook || r.RCLocal.Hook != HookAbsent {
		t.Errorf("selfcheck: %+v", r.RCLocal)
	}
}

func TestHookCommandEdges(t *testing.T) {
	s := fsRoot(t)
	var e *Error
	if _, err := s.Hook("install", false); !errors.As(err, &e) || e.Code != "rclocal_missing" {
		t.Errorf("install without rc.local: %v", err)
	}
	if res, err := s.Hook("remove", false); err != nil || res.Hook != HookAbsent || res.Changed {
		t.Errorf("remove without rc.local: %+v %v", res, err)
	}
	if exists(s.RCLocal) {
		t.Fatal("rc.local must never be created")
	}
	// A symlinked rc.local is written where it points; the link stays.
	real := filepath.Join(filepath.Dir(s.RCLocal), "rc.local.real")
	write(t, real, "exit 0\n", 0o644)
	if err := os.Symlink("rc.local.real", s.RCLocal); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Hook("install", false); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Lstat(s.RCLocal); err != nil || st.Mode()&os.ModeSymlink == 0 {
		t.Error("the symlink was replaced")
	}
	if got := read(t, real); got != HookLine+"\nexit 0\n" {
		t.Errorf("target: %q", got)
	}
}

// Review finding 14: SELinux enforces on B02, and the rename gives rc.local a
// new inode, so its label is restored after every write where restorecon is.
func TestRCLocalLabelIsRestored(t *testing.T) {
	f := newFakeSys(t)
	write(t, f.s.RCLocal, stockLike, 0o644)
	if _, err := f.s.Hook("install", false); err != nil {
		t.Fatal(err)
	}
	real, err := filepath.EvalSymlinks(f.s.RCLocal) // the file itself is relabelled
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(f.r.Calls, "/usr/sbin/restorecon "+real) {
		t.Errorf("no restorecon after the write: %q", f.r.Calls)
	}
	f.r.Calls = nil
	f.s.LookPath = func(file string) (string, error) { return "", exec.ErrNotFound } // a firmware without it
	if _, err := f.s.Hook("remove", false); err != nil {
		t.Fatalf("remove without restorecon: %v", err)
	}
	if len(f.r.Calls) != 0 {
		t.Errorf("calls without restorecon: %q", f.r.Calls)
	}
}
