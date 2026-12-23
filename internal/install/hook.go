package install

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"regexp"

	"github.com/devXpro/backpocket/internal/atomicfile"
	"github.com/devXpro/backpocket/internal/layout"
)

// The autostart: exactly one line in /etc/rc.local, before its final exit.
// The firmware runs rc.local with "sh /etc/rc.local" and waits for it, so the
// line starts the launcher in the background and returns at once.
const (
	HookLine       = "[ -x /data/backpocket/start.sh ] && ( /data/backpocket/start.sh >/dev/null 2>&1 & ) # backpocket"
	LegacyHookLine = "[ -x /data/homenet/start.sh ] && ( /data/homenet/start.sh >/dev/null 2>&1 & )"
)

// Hook states.
const (
	HookInstalled = "installed"
	HookAbsent    = "absent"
)

// HookResult is the answer of "backpocket hook install|remove|status".
type HookResult struct {
	Hook    string `json:"hook"`
	Changed bool   `json:"changed"`
}

// exitLine is a top-level exit (not indented): where rc.local stops running.
var exitLine = regexp.MustCompile(`^exit(\s|$)`)

// line is one line of rc.local with its own terminator ("\n", "\r\n" or ""
// for a last line without one), so every other line is written back byte
// for byte.
type line struct{ text, end string }

func splitLines(b []byte) []line {
	var out []line
	for len(b) > 0 {
		i := bytes.IndexByte(b, '\n')
		if i < 0 {
			out = append(out, line{text: string(b)})
			break
		}
		text, end := string(b[:i]), "\n"
		if len(text) > 0 && text[len(text)-1] == '\r' {
			text, end = text[:len(text)-1], "\r\n"
		}
		out = append(out, line{text, end})
		b = b[i+1:]
	}
	return out
}

func joinLines(lines []line) []byte {
	var b bytes.Buffer
	for _, l := range lines {
		b.WriteString(l.text)
		b.WriteString(l.end)
	}
	return b.Bytes()
}

func isLine(l line, want string) bool { return string(bytes.TrimSpace([]byte(l.text))) == want }

func firstExit(lines []line) int {
	for i, l := range lines {
		if exitLine.MatchString(l.text) {
			return i
		}
	}
	return -1
}

// HookState is "installed" when rc.local holds the hook line exactly once
// and before its first top-level exit (so it runs), else "absent".
func HookState(rc []byte) string {
	lines := splitLines(rc)
	exit, at, n := firstExit(lines), -1, 0
	for i, l := range lines {
		if isLine(l, HookLine) {
			at, n = i, n+1
		}
	}
	if n == 1 && (exit < 0 || at < exit) {
		return HookInstalled
	}
	return HookAbsent
}

// HasLegacyHook reports whether rc.local still starts the old /data/homenet launcher.
func HasLegacyHook(rc []byte) bool {
	for _, l := range splitLines(rc) {
		if isLine(l, LegacyHookLine) {
			return true
		}
	}
	return false
}

// withoutHooks drops every copy of the hook line and of the legacy line.
func withoutHooks(lines []line) []line {
	out := make([]line, 0, len(lines))
	for _, l := range lines {
		if !isLine(l, HookLine) && !isLine(l, LegacyHookLine) {
			out = append(out, l)
		}
	}
	return out
}

// AddHook returns rc with the hook line right before the first top-level
// exit (at the end when there is none) and without the legacy line. Every
// other line stays as it was; a file already in that shape comes back
// unchanged.
func AddHook(rc []byte) []byte {
	if HookState(rc) == HookInstalled && !HasLegacyHook(rc) {
		return rc
	}
	lines := withoutHooks(splitLines(rc))
	end := "\n"
	at := firstExit(lines)
	if at >= 0 {
		end = lines[at].end
		if end == "" {
			end = "\n"
		}
	} else {
		at = len(lines)
		for _, l := range lines {
			if l.end != "" {
				end = l.end // the file's own line ending
			}
		}
		if at > 0 && lines[at-1].end == "" {
			lines[at-1].end = end // the old last line needs its newline now that a line follows
		}
	}
	lines = append(lines[:at], append([]line{{HookLine, end}}, lines[at:]...)...)
	return joinLines(lines)
}

// RemoveHooks returns rc without the hook line and the legacy line.
func RemoveHooks(rc []byte) []byte {
	lines := splitLines(rc)
	kept := withoutHooks(lines)
	if len(kept) == len(lines) {
		return rc
	}
	return joinLines(kept)
}

// Hook runs "backpocket hook install|remove|status". install also clears
// what keeps Backpocket from starting at boot (DISABLE, STOP and the boot
// guard's count): installing the hook means "start it".
func (s System) Hook(action string) (HookResult, error) {
	if action != "install" && action != "remove" && action != "status" {
		return HookResult{}, fail("usage", "hook install|remove|status")
	}
	rc, err := os.ReadFile(s.RCLocal)
	switch {
	case errors.Is(err, os.ErrNotExist):
		if action == "install" {
			return HookResult{}, fail("rclocal_missing", "%s does not exist", s.RCLocal)
		}
		return HookResult{Hook: HookAbsent}, nil
	case err != nil:
		return HookResult{}, fail("rclocal_unreadable", "%v", err)
	}
	var next []byte
	switch action {
	case "status":
		return HookResult{Hook: HookState(rc)}, nil
	case "install":
		next = AddHook(rc)
	default:
		next = RemoveHooks(rc)
	}
	changed := !bytes.Equal(next, rc)
	if changed {
		if err := s.writeRCLocal(rc, next, true); err != nil {
			return HookResult{}, err
		}
		s.logf("rc.local: hook %s", action)
	}
	if action == "install" {
		for _, name := range []string{layout.Disable, layout.Stop, layout.FailedBoots} {
			if err := os.Remove(filepath.Join(s.Dir, name)); err == nil {
				s.logf("removed %s: Backpocket starts at the next boot", name)
				changed = true
			}
		}
	}
	return HookResult{Hook: HookState(next), Changed: changed}, nil
}

// writeRCLocal keeps a copy of the old content in the Backpocket folder (if
// backup), then replaces rc.local atomically: a temporary file next to it,
// synced, renamed over it, the folder synced. The file keeps its mode. A
// symlinked rc.local is written where it points.
func (s System) writeRCLocal(old, next []byte, backup bool) error {
	path, err := filepath.EvalSymlinks(s.RCLocal)
	if err != nil {
		return fail("rclocal_unreadable", "%v", err)
	}
	st, err := os.Stat(path)
	if err != nil {
		return fail("rclocal_unreadable", "%v", err)
	}
	if backup {
		if err := os.MkdirAll(s.Dir, 0o755); err != nil {
			return fail("backup_failed", "%v", err)
		}
		if err := atomicfile.Write(filepath.Join(s.Dir, layout.RCLocalBackup), old, 0o644); err != nil {
			return fail("backup_failed", "%v", err)
		}
	}
	if err := atomicfile.Write(path, next, st.Mode().Perm()); err != nil {
		return fail("rclocal_write_failed", "%v", err)
	}
	return nil
}
