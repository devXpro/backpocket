package install

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/devXpro/backpocket/internal/atomicfile"
	"github.com/devXpro/backpocket/internal/layout"
)

// The autostart: exactly one line in /etc/rc.local, before its final exit.
// The firmware runs rc.local with "sh /etc/rc.local" and waits for it, so the
// line starts the launcher in the background and returns at once. A line
// counts as ours (or as the legacy one) when it is the command exactly, maybe
// followed by whitespace and a "#" comment: the old install wrote its line
// with "# homenet autostart" after it.
const (
	HookLine       = hookCommand + " # backpocket"
	LegacyHookLine = "[ -x /data/homenet/start.sh ] && ( /data/homenet/start.sh >/dev/null 2>&1 & )"

	hookCommand = "[ -x /data/backpocket/start.sh ] && ( /data/backpocket/start.sh >/dev/null 2>&1 & )"
)

// Hook states.
const (
	HookInstalled = "installed"
	HookAbsent    = "absent"
)

// HookResult is the answer of "backpocket hook install [--fresh]|remove|status".
type HookResult struct {
	Hook    string `json:"hook"`
	Changed bool   `json:"changed"`
}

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

// runs reports whether a line is this command: exactly it, maybe followed by
// whitespace and a "#" comment. Anything else after it, or the command
// spelled any other way, does not count.
func runs(l line, command string) bool {
	rest, ok := strings.CutPrefix(strings.TrimSpace(l.text), command)
	if !ok || rest == "" {
		return ok
	}
	comment := strings.TrimLeft(rest, " \t")
	return len(comment) < len(rest) && strings.HasPrefix(comment, "#")
}

func isHook(l line) bool { return runs(l, hookCommand) || runs(l, LegacyHookLine) }

// exitWord is an exit command anywhere in a line of code.
var exitWord = regexp.MustCompile(`(^|[\s;&|(){}])exit([\s;&|)}]|$)`)

// shape is what Backpocket understands of an rc.local: exit is the index of
// its final "exit 0" (-1 when it has no exit at all).
type shape struct{ exit int }

// readShape reads rc.local the conservative way. Backpocket edits only a file
// whose last statement is "exit 0" at column 0, with no other exit anywhere,
// or a file with no exit at all, and only when its own line and the legacy
// line stand alone at top level. Anything else (an indented or a second exit,
// an exit in a function or an if, a heredoc, a quote or a line that goes on
// to the next line, unbalanced blocks, a hook line inside a block) is
// "unusual", and the file is left as it is.
func readShape(lines []line) (shape, bool) {
	exits, final, depth, last := 0, -1, 0, -1
	for i, l := range lines {
		code := strings.TrimSpace(l.text)
		if code == "" || strings.HasPrefix(code, "#") {
			continue
		}
		last = i
		if strings.Contains(code, "<<") || strings.HasSuffix(code, `\`) ||
			strings.Count(code, `"`)%2 != 0 || strings.Count(code, "'")%2 != 0 || strings.Count(code, "`")%2 != 0 {
			return shape{}, false
		}
		if isHook(l) && depth != 0 {
			return shape{}, false
		}
		if exitWord.MatchString(code) {
			exits++
			if strings.TrimRight(l.text, " \t") == "exit 0" && depth == 0 {
				final = i
			}
		}
		if depth = blocks(code, depth); depth < 0 {
			return shape{}, false
		}
	}
	switch {
	case depth != 0:
		return shape{}, false
	case exits == 0:
		return shape{exit: -1}, true
	case exits == 1 && final >= 0 && final == last:
		return shape{exit: final}, true
	}
	return shape{}, false
}

// blocks follows a line's shell blocks: the keywords that open and close
// them where a command starts, and standalone braces and parentheses.
func blocks(code string, depth int) int {
	start := true
	for _, tok := range strings.Fields(strings.ReplaceAll(code, ";", " ; ")) {
		if strings.HasPrefix(tok, "#") {
			break
		}
		switch {
		case tok == "{" || tok == "(":
			depth++
		case tok == "}" || tok == ")":
			depth--
		case start && (tok == "if" || tok == "case" || tok == "while" || tok == "until" || tok == "for" || tok == "select"):
			depth++
		case start && (tok == "fi" || tok == "esac" || tok == "done"):
			depth--
		}
		switch tok {
		case ";", "&&", "||", "&", "|", "!", "{", "(", "if", "then", "do", "else", "elif", "while", "until":
			start = true
		default:
			start = false
		}
	}
	return depth
}

// RCLocalUsual reports whether Backpocket may edit this rc.local.
func RCLocalUsual(rc []byte) bool {
	_, ok := readShape(splitLines(rc))
	return ok
}

// HookState is "installed" when rc.local is one Backpocket can read and
// holds the hook line exactly once, at top level and before the final exit
// (so it runs), else "absent".
func HookState(rc []byte) string {
	lines := splitLines(rc)
	if _, ok := readShape(lines); !ok {
		return HookAbsent
	}
	n := 0
	for _, l := range lines {
		if runs(l, hookCommand) {
			n++
		}
	}
	if n == 1 {
		return HookInstalled
	}
	return HookAbsent
}

// HasLegacyHook reports whether rc.local still starts the old /data/homenet launcher.
func HasLegacyHook(rc []byte) bool {
	for _, l := range splitLines(rc) {
		if runs(l, LegacyHookLine) {
			return true
		}
	}
	return false
}

// errUnusual is the refusal to touch an rc.local Backpocket cannot read for sure.
var errUnusual = fail("rclocal_unusual", "/etc/rc.local has an unusual shape (an exit that is not the last statement, a heredoc, a hook line inside a block, ...): it is left as it is")

// AddHook returns rc with the hook line right before the final "exit 0" (at
// the end when there is no exit) and without the legacy line. Every other
// line stays as it was; a file already in that shape comes back unchanged.
// An unusual file is refused.
func AddHook(rc []byte) ([]byte, error) {
	if !RCLocalUsual(rc) {
		return nil, errUnusual
	}
	if HookState(rc) == HookInstalled && !HasLegacyHook(rc) {
		return rc, nil
	}
	lines := withoutHooks(splitLines(rc))
	sh, _ := readShape(lines)
	end := "\n"
	at := sh.exit
	if at >= 0 {
		if lines[at].end != "" {
			end = lines[at].end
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
	return joinLines(lines), nil
}

// RemoveHooks returns rc without the hook line and the legacy line. An
// unusual file is refused.
func RemoveHooks(rc []byte) ([]byte, error) {
	if !RCLocalUsual(rc) {
		return nil, errUnusual
	}
	lines := splitLines(rc)
	kept := withoutHooks(lines)
	if len(kept) == len(lines) {
		return rc, nil
	}
	return joinLines(kept), nil
}

// withoutHooks drops every copy of the hook line and of the legacy line
// (readShape has made sure they stand alone at top level).
func withoutHooks(lines []line) []line {
	out := make([]line, 0, len(lines))
	for _, l := range lines {
		if !isHook(l) {
			out = append(out, l)
		}
	}
	return out
}

// startBlockers keep Backpocket from starting: every hook install clears
// them, because installing the hook means "start this build".
var startBlockers = []string{layout.Disable, layout.Stop, layout.FailedBoots, layout.BootFailed, layout.SlowStart}

// updateLeftovers are an update's: they would roll the build back to the one
// before that update. "hook install --fresh" clears them as well; Setup asks
// for it only after placing new files, which an old .prev must never replace.
// A plain hook install keeps them, so an update still pending keeps its way
// back.
var updateLeftovers = []string{layout.PendingUpdate, layout.PendingFails, layout.RolledBack,
	layout.Binary + layout.Prev, layout.Launcher + layout.Prev}

// Hook runs "backpocket hook install|remove|status"; fresh ("hook install
// --fresh") also clears an update's leftovers.
func (s System) Hook(action string, fresh bool) (HookResult, error) {
	if action != "install" && action != "remove" && action != "status" || fresh && action != "install" {
		return HookResult{}, fail("usage", "hook install [--fresh]|remove|status")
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
		next, err = AddHook(rc)
	default:
		next, err = RemoveHooks(rc)
	}
	if err != nil {
		return HookResult{}, err
	}
	changed := !bytes.Equal(next, rc)
	if changed {
		if err := s.writeRCLocal(rc, next, true); err != nil {
			return HookResult{}, err
		}
		s.logf("rc.local: hook %s", action)
	}
	if action == "install" {
		clear := startBlockers
		if fresh {
			clear = append(slices.Clone(startBlockers), updateLeftovers...)
		}
		for _, name := range clear {
			if err := os.Remove(filepath.Join(s.Dir, name)); err == nil {
				s.logf("removed %s: this build starts at the next boot", name)
				changed = true
			}
		}
	}
	return HookResult{Hook: HookState(next), Changed: changed}, nil
}

// writeRCLocal keeps a copy of the old content in the Backpocket folder (if
// backup), then replaces rc.local atomically: a temporary file next to it,
// synced, renamed over it, the folder synced. The file keeps its mode, and,
// where restorecon is there (SELinux enforces on the U60 Pro's firmware),
// its security label. A symlinked rc.local is written where it points.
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
	if s.LookPath != nil && s.Runner != nil {
		if restorecon, err := s.LookPath("restorecon"); err == nil {
			if out, err := s.Runner.Run(restorecon, path); err != nil {
				s.logf("restorecon %s: %v %s", path, err, out)
			}
		}
	}
	return nil
}
