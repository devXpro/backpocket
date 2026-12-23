package flow

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/devXpro/backpocket/internal/setup/adb"
)

// Paths on the router. Setup writes only under these, plus what the router
// commands themselves do (the rc.local hook through "backpocket hook").
const (
	stageDir   = "/tmp/backpocket-setup"
	stageBin   = stageDir + "/backpocket"
	stageStart = stageDir + "/start.sh"
	installDir = "/data/backpocket"
	installBin = installDir + "/backpocket"
	legacyDir  = "/data/homenet"
)

// sh runs one command on the router.
func (s *session) sh(ctx context.Context, cmd string) (adb.ShellResult, error) {
	return s.tool.Shell(ctx, s.serial, cmd)
}

// must runs a command that has to succeed.
func (s *session) must(ctx context.Context, cmd string) (string, error) {
	res, err := s.sh(ctx, cmd)
	if err != nil {
		return "", err
	}
	if res.Code != 0 {
		return res.Out, fmt.Errorf("%s: exit %d: %s", firstWord(cmd), res.Code, lastLine(res.Out))
	}
	return res.Out, nil
}

func firstWord(cmd string) string {
	f := strings.Fields(cmd)
	if len(f) == 0 {
		return cmd
	}
	if len(f) > 1 && strings.HasSuffix(f[0], "/backpocket") {
		return "backpocket " + f[1]
	}
	return f[0]
}

func lastLine(out string) string {
	out = strings.TrimSpace(out)
	if i := strings.LastIndexByte(out, '\n'); i >= 0 {
		out = out[i+1:]
	}
	if len(out) > 300 {
		out = out[:300]
	}
	return out
}

// bpError is a router command's own failure: its stable code and message.
type bpError struct {
	Command, Code, Message string
}

func (e *bpError) Error() string {
	return fmt.Sprintf("backpocket %s: %s: %s", e.Command, e.Code, e.Message)
}

// errCode returns the router command's error code in err, "" when there is none.
func errCode(err error) string {
	var e *bpError
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}

// bp runs one of Backpocket's router commands and decodes its JSON answer
// into v (when not nil). A failure carries the command's error code.
func (s *session) bp(ctx context.Context, bin string, args string, v any) error {
	res, err := s.sh(ctx, bin+" "+args)
	if err != nil {
		return err
	}
	if res.Code != 0 {
		var e struct {
			Error   string `json:"error"`
			Message string `json:"message"`
		}
		if decodeJSON(res.Out, &e) == nil && e.Error != "" {
			return &bpError{Command: args, Code: e.Error, Message: e.Message}
		}
		return fmt.Errorf("backpocket %s: exit %d: %s", args, res.Code, lastLine(res.Out))
	}
	if v == nil {
		return nil
	}
	if err := decodeJSON(res.Out, v); err != nil {
		return fmt.Errorf("backpocket %s: unexpected answer: %s", args, lastLine(res.Out))
	}
	return nil
}

// decodeJSON decodes the JSON object a command printed (on one line or
// several), skipping anything printed before it.
func decodeJSON(out string, v any) error {
	return json.NewDecoder(strings.NewReader(jsonBlock(out))).Decode(v)
}

// ubus runs a stock ubus call on the router (the same call the stock web
// makes over HTTP) and returns its JSON answer.
func (s *session) ubus(ctx context.Context, object, method, args string) (string, error) {
	return s.must(ctx, "ubus call "+object+" "+method+" "+adb.Quote(args))
}

// exists runs test -e.
func (s *session) exists(ctx context.Context, path string) (bool, error) {
	res, err := s.sh(ctx, "test -e "+adb.Quote(path))
	if err != nil {
		return false, err
	}
	return res.Code == 0, nil
}

// stage pushes the payload to /tmp/backpocket-setup on the router and
// checks it arrived whole and runs.
func (s *session) stage(ctx context.Context) error {
	p := s.e.cfg.Payload
	tmp, err := os.MkdirTemp("", "backpocket-setup-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	files := []struct {
		local, remote string
		data          []byte
	}{
		{filepath.Join(tmp, "backpocket"), stageBin, p.Binary},
		{filepath.Join(tmp, "start.sh"), stageStart, p.StartSh},
	}
	if _, err := s.must(ctx, "mkdir -p "+stageDir); err != nil {
		return err
	}
	for _, f := range files {
		if err := os.WriteFile(f.local, f.data, 0o600); err != nil {
			return err
		}
		if err := s.tool.Push(ctx, s.serial, f.local, f.remote); err != nil {
			return err
		}
	}
	if _, err := s.must(ctx, "chmod 755 "+stageBin+" "+stageStart); err != nil {
		return err
	}
	for _, f := range files {
		res, err := s.sh(ctx, "sha256sum "+f.remote)
		if err != nil {
			return err
		}
		if res.Code == 127 {
			continue // no sha256sum on this firmware; adb push checks the transfer itself
		}
		sum := sha256.Sum256(f.data)
		if res.Code != 0 || !strings.HasPrefix(strings.TrimSpace(res.Out), hex.EncodeToString(sum[:])) {
			return fmt.Errorf("%s arrived damaged", f.remote)
		}
	}
	return nil
}

// selfcheck is what Setup reads from "backpocket selfcheck". The rest of
// the answer goes into diagnostics as it is.
type selfcheck struct {
	Problems  []string          `json:"problems"`
	Conflicts []json.RawMessage `json:"conflicts"`
	Installs  struct {
		Homenet    install `json:"homenet"`
		Backpocket install `json:"backpocket"`
	} `json:"installs"`
}

type install struct {
	Present bool `json:"present"`
	Running bool `json:"running"`
}

// conflictNames turns the conflicts into short texts: strings as they are,
// objects by their name, path or message.
func (c selfcheck) conflictNames() []string {
	var out []string
	for _, raw := range c.Conflicts {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			out = append(out, s)
			continue
		}
		var o map[string]any
		if json.Unmarshal(raw, &o) == nil {
			for _, k := range []string{"name", "id", "path", "message"} {
				if v, ok := o[k].(string); ok && v != "" {
					out = append(out, v)
					break
				}
			}
		}
	}
	return out
}

// installed reads the version of the Backpocket in /data/backpocket, "" when
// there is none.
func (s *session) installed(ctx context.Context) (string, error) {
	ok, err := s.exists(ctx, installBin)
	if err != nil || !ok {
		return "", err
	}
	var v struct {
		Version string `json:"version"`
	}
	if err := s.bp(ctx, installBin, "version", &v); err != nil {
		return "unknown", nil // there, but it won't say: replace it
	}
	return v.Version, nil
}

// autoUpdates reads the router's Automatic Updates setting (stock
// "Auto-check New Version", uci zwrt_zte_dm.dm_update.dm_update_mode):
// "1" on, "0" off, "" unknown.
func (s *session) autoUpdates(ctx context.Context) string {
	out, err := s.ubus(ctx, "uci", "get", `{"config":"zwrt_zte_dm","section":"dm_update"}`)
	if err != nil {
		return ""
	}
	var v struct {
		Values map[string]any `json:"values"`
	}
	if decodeJSON(out, &v) != nil {
		return ""
	}
	mode, _ := v.Values["dm_update_mode"].(string)
	return mode
}

// jsonBlock returns the text from the first "{" on: ubus pretty-prints over
// several lines.
func jsonBlock(out string) string {
	if i := strings.IndexByte(out, '{'); i >= 0 {
		return out[i:]
	}
	return out
}
