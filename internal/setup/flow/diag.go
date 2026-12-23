package flow

import (
	"archive/zip"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// IssueURL is where users report problems.
const IssueURL = "https://github.com/devXpro/backpocket/issues/new"

// diagFile reports whether a file in Backpocket's folder goes into
// diagnostics: logs and the launcher's reason files only, never profiles,
// sessions or state.
func diagFile(name string) bool {
	switch name {
	case "DISABLE", "STOP", "channel", "auto-install", "failed-boots", "pending-update", "rolled-back", "stopped",
		"update.json":
		return true
	}
	for _, suffix := range []string{".log", ".log.1", ".log.old", ".reason"} {
		if strings.HasSuffix(name, suffix) {
			return true
		}
	}
	return false
}

var redactions = []struct {
	re   *regexp.Regexp
	with string
}{
	// key = value and "key": "value" for anything secret-looking.
	{regexp.MustCompile(`(?i)("?[a-z_]*(?:private_?key|preshared_?key|password|passwd|token|secret|session|cookie|salt)[a-z_]*"?\s*[:=]\s*)("[^"]*"|\S+)`), `$1[removed]`},
	// The tunnel's endpoint names the owner's home.
	{regexp.MustCompile(`(?i)("?endpoint"?\s*[:=]\s*)("[^"]*"|\S+)`), `$1[removed]`},
	// WireGuard keys anywhere (44 characters of base64).
	{regexp.MustCompile(`[A-Za-z0-9+/]{42}[AEIMQUYcgkosw048]=`), `[key removed]`},
	// Long hex strings: session ids, salts, hashes.
	{regexp.MustCompile(`\b[0-9a-fA-F]{32,}\b`), `[hex removed]`},
}

// Redact removes passwords, tokens, keys and the tunnel endpoint from text.
func Redact(text string) string {
	for _, r := range redactions {
		text = r.re.ReplaceAllString(text, r.with)
	}
	return text
}

// diagnostics collects Backpocket's logs and selfcheck into a zip on this
// computer. It changes nothing on the router but the USB mode, which it puts
// back.
func (e *Engine) diagnostics(ctx context.Context, r *Router, t Target) error {
	e.setOp("diagnostics", nil)
	s, err := e.connect(ctx, "diagnostics", r, t)
	if err != nil {
		return err
	}
	defer func() {
		s.finish(ctx)
		s.password = ""
	}()
	if _, err := s.check(ctx, false); err != nil {
		return err
	}
	st := e.newSteps("collecting", nil, "collect", "save")
	files := map[string]string{}
	err = st.run("collect", func() error {
		add := func(name, cmd string) {
			res, err := s.sh(ctx, cmd)
			text := res.Out
			if err != nil {
				text = "error: " + err.Error()
			} else if res.Code != 0 {
				text += fmt.Sprintf("\n(exit %d)", res.Code)
			}
			files[name] = Redact(text) + "\n"
		}
		add("selfcheck.json", stageBin+" selfcheck")
		add("hook.json", stageBin+" hook status")
		add("version-installed.json", installBin+" version")
		for _, dir := range []string{installDir, legacyDir} {
			base := filepath.Base(dir)
			add("ls-"+base+".txt", "ls -la "+dir)
			res, err := s.sh(ctx, "ls -1 "+dir)
			if err != nil || res.Code != 0 {
				continue
			}
			for _, name := range strings.Split(res.Out, "\n") {
				name = strings.TrimSpace(name)
				if diagFile(name) && !strings.ContainsAny(name, "/'\\ ") {
					add("logs/"+base+"/"+name, "tail -n 3000 "+dir+"/"+name)
				}
			}
		}
		_, _ = s.sh(ctx, "rm -rf "+stageDir)
		return nil
	})
	if err != nil {
		return fail("err.collect", err)
	}
	var path string
	if err := st.run("save", func() error {
		var err error
		path, err = e.writeDiag(r, files)
		return err
	}); err != nil {
		return fail("err.save", err)
	}
	s.finish(ctx)
	for {
		a, err := e.ask(ctx, screen{Name: "diag-done", Data: map[string]any{"path": path, "issue": IssueURL}},
			"reveal", "home")
		if err != nil {
			return err
		}
		if a.Action != "reveal" {
			return errBack
		}
		if e.cfg.Desktop != nil {
			_ = e.cfg.Desktop.Reveal(path)
		}
	}
}

func (e *Engine) writeDiag(r *Router, files map[string]string) (string, error) {
	dir := e.cfg.DiagDir
	if dir == "" {
		dir = os.TempDir()
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	path := filepath.Join(dir, "backpocket-diagnostics-"+time.Now().Format("20060102-150405")+".zip")
	f, err := os.Create(path)
	if err != nil {
		return "", err
	}
	zw := zip.NewWriter(f)
	readme := fmt.Sprintf("Backpocket diagnostics\n\nSetup %s carrying Backpocket %s, on %s.\nRouter: %s, firmware %s.\n\n"+
		"Logs and checks only. Passwords, tokens, keys and the VPN endpoint are removed.\n",
		e.cfg.SetupVersion, e.cfg.Payload.Version, e.cfg.GOOS, r.Model, r.Firmware)
	files["README.txt"] = readme
	for name, text := range files {
		w, err := zw.Create(name)
		if err != nil {
			_ = f.Close()
			return "", err
		}
		if _, err := w.Write([]byte(text)); err != nil {
			_ = f.Close()
			return "", err
		}
	}
	if err := zw.Close(); err != nil {
		_ = f.Close()
		return "", err
	}
	return path, f.Close()
}
