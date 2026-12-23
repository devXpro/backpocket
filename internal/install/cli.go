package install

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"runtime"

	"github.com/devXpro/backpocket/internal/buildinfo"
)

// Commands lists the router commands Main runs (docs/router-cli.md).
var Commands = []string{"version", "selftest", "selfcheck", "hook", "migrate", "uninstall"}

// Main runs one router command and prints its single JSON object, one line,
// to out. Exit code 0 on success; otherwise 1 (2 for a usage error) and
// {"error": "<code>", "message": "..."}.
func Main(args []string, s System, out io.Writer) int {
	write := func(v any) {
		b, err := json.Marshal(v)
		if err != nil {
			b = []byte(`{"error":"internal","message":"cannot encode the answer"}`)
		}
		_, _ = out.Write(append(b, '\n'))
	}
	failWith := func(err error) int {
		var e *Error
		if !errors.As(err, &e) {
			e = &Error{Code: "internal", Message: err.Error()}
		}
		write(map[string]string{"error": e.Code, "message": e.Message})
		if e.Code == "usage" {
			return 2
		}
		return 1
	}
	usage := fail("usage", "backpocket version|selftest|selfcheck|hook install [--fresh]|hook remove|hook status|migrate|uninstall")
	if len(args) == 0 {
		return failWith(usage)
	}
	var (
		v   any
		err error
	)
	switch cmd := args[0]; {
	case cmd == "hook":
		if len(args) == 2 || len(args) == 3 && args[2] == "--fresh" {
			v, err = s.Hook(args[1], len(args) == 3)
		} else {
			err = usage
		}
	case len(args) > 1:
		err = usage
	case cmd == "version":
		v = Version()
	case cmd == "selftest":
		v, err = selftest()
	case cmd == "selfcheck":
		v = s.SelfCheck()
	case cmd == "migrate":
		v, err = s.Migrate()
	case cmd == "uninstall":
		v, err = s.Uninstall()
	default:
		err = usage
	}
	if err != nil {
		return failWith(err)
	}
	write(v)
	return 0
}

// VersionInfo is the answer of "backpocket version".
type VersionInfo struct {
	Version string `json:"version"`
	Commit  string `json:"commit"`
}

// Version returns this build's version and commit.
func Version() VersionInfo {
	v, c := buildinfo.Get()
	return VersionInfo{Version: v, Commit: c}
}

// SelftestResult is the answer of "backpocket selftest".
type SelftestResult struct {
	OK      bool   `json:"ok"`
	Version string `json:"version"`
	Commit  string `json:"commit"`
	Arch    string `json:"arch"`
}

// selftest proves the binary runs on this CPU: the runtime starts, hashing
// and JSON work. It touches nothing.
func selftest() (SelftestResult, error) {
	sum := sha256.Sum256([]byte("backpocket"))
	if hex.EncodeToString(sum[:4]) != "fb3a60de" {
		return SelftestResult{}, fail("selftest_failed", "sha256 gives a wrong answer")
	}
	v := Version()
	return SelftestResult{OK: true, Version: v.Version, Commit: v.Commit, Arch: runtime.GOARCH}, nil
}
