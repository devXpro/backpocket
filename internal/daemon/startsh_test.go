package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"

	"github.com/devXpro/backpocket/internal/fakerouter"
	"github.com/devXpro/backpocket/internal/profiles"
	"github.com/devXpro/backpocket/internal/tunnel"
)

// The boot script (deploy/start.sh) runs for real, under dash when the system
// has it (the nearest to busybox ash), else sh. Its "ip" is this test binary
// behind a symlink: with BACKPOCKET_FAKE_ROUTER set, it acts on a fake router
// whose state lives in that JSON file.
func TestMain(m *testing.M) {
	if state := os.Getenv("BACKPOCKET_FAKE_ROUTER"); state != "" {
		os.Exit(fakeCommand(state, filepath.Base(os.Args[0]), os.Args[1:]))
	}
	os.Exit(m.Run())
}

func fakeCommand(statePath, name string, args []string) int {
	r := fakerouter.New()
	if b, err := os.ReadFile(statePath); err == nil {
		if err := json.Unmarshal(b, r); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 2
		}
	}
	out, err := r.Run(name, args...)
	b, merr := json.Marshal(r)
	if merr != nil || os.WriteFile(statePath, b, 0o600) != nil {
		fmt.Fprintln(os.Stderr, "fake router: cannot save state")
		return 2
	}
	if out != "" {
		fmt.Println(out)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

type boot struct {
	t     *testing.T
	dir   string // BACKPOCKET_DIR
	state string // the fake router's state file
	env   []string
}

func newBoot(t *testing.T, stateJSON string) *boot {
	t.Helper()
	dir, bin := t.TempDir(), t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(exe, filepath.Join(bin, "ip")); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		filepath.Join(bin, "sleep"):      "#!/bin/sh\nexit 0\n",                            // the boot-marker wait must not take minutes
		filepath.Join(dir, "backpocket"): "#!/bin/sh\ntouch \"$BACKPOCKET_DIR/DISABLE\"\n", // one "serve", then the launcher stops
	}
	for path, body := range files {
		if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if stateJSON != "" {
		if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte(stateJSON), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	b := &boot{t: t, dir: dir, state: filepath.Join(t.TempDir(), "router.json")}
	b.env = []string{"PATH=" + bin + ":/usr/bin:/bin", "BACKPOCKET_DIR=" + dir, "BACKPOCKET_FAKE_ROUTER=" + b.state}
	return b
}

// run starts the launcher once, as rc.local does at boot.
func (b *boot) run() {
	b.t.Helper()
	shell := "sh"
	if p, err := exec.LookPath("dash"); err == nil {
		shell = p
	}
	cmd := exec.Command(shell, filepath.Join("..", "..", "deploy", "start.sh"))
	cmd.Env = b.env
	if out, err := cmd.CombinedOutput(); err != nil {
		b.t.Fatalf("start.sh: %v\n%s", err, out)
	}
	if err := os.Remove(filepath.Join(b.dir, "DISABLE")); err != nil {
		b.t.Fatalf("the launcher never ran serve: %v", err)
	}
}

func (b *boot) router() *fakerouter.Router {
	b.t.Helper()
	r := fakerouter.New()
	data, err := os.ReadFile(b.state)
	if errors.Is(err, os.ErrNotExist) {
		return r
	}
	if err != nil || json.Unmarshal(data, r) != nil {
		b.t.Fatalf("router state: %v", err)
	}
	return r
}

func TestBootScriptArmsBothKillSwitchesAndTheDaemonAdoptsThem(t *testing.T) {
	// The new state format, and the old binary's ("enabled": true with a space).
	for _, state := range []string{`{"enabled":true,"profile":""}`, `{"enabled": true}`} {
		b := newBoot(t, state)
		b.run()
		r := b.router()
		want := []string{"ip rule show", "ip rule add iif br-lan unreachable pref 91", "ip -6 rule show", "ip -6 rule add iif br-lan unreachable pref 91"}
		if !r.KillSwitch() || !r.KillSwitch6() || !slices.Equal(r.Calls, want) {
			t.Fatalf("state %s: kill=%v kill6=%v calls=%q", state, r.KillSwitch(), r.KillSwitch6(), r.Calls)
		}
		b.run() // the launcher started again without a reboot
		if r = b.router(); len(r.Rules[91]) != 1 || len(r.Rules6[91]) != 1 || len(r.Calls) != len(want)+2 {
			t.Fatalf("second start: rules %v / %v, calls %q", r.Rules[91], r.Rules6[91], r.Calls)
		}

		// The daemon starts on this router with the tunnel on.
		priv, _ := wgtypes.GeneratePrivateKey()
		peer, _ := wgtypes.GeneratePrivateKey()
		conf := fmt.Sprintf("[Interface]\nPrivateKey=%s\nAddress=10.5.5.7/32\nDNS=10.5.5.1\n[Peer]\nPublicKey=%s\nEndpoint=h.example.net:51820\n", priv, peer.PublicKey())
		if err := os.WriteFile(filepath.Join(b.dir, "profile.conf"), []byte(conf), 0o600); err != nil {
			t.Fatal(err)
		}
		d := &Daemon{Cfg: tunnel.Default(), ProfilePath: filepath.Join(b.dir, "profile.conf"), StatePath: filepath.Join(b.dir, "state.json"),
			Profiles: &profiles.Store{Dir: filepath.Join(b.dir, "profiles"), MetaPath: filepath.Join(b.dir, "profiles.json"), Now: time.Now},
			Runner:   r, Dev: r, Now: time.Now, Stale: time.Minute, Log: log.New(io.Discard, "", 0),
			Resolve: func(string) (*net.UDPAddr, error) {
				return &net.UDPAddr{IP: net.IPv4(203, 0, 113, 7), Port: 51820}, nil
			}}
		if err := d.Load(); err != nil {
			t.Fatal(err)
		}
		booted := len(r.Calls)
		d.Run(time.Hour, closed())
		for _, c := range r.Calls[booted:] {
			if strings.Contains(c, "rule add iif br-lan unreachable") || strings.Contains(c, "rule del pref 91") {
				t.Errorf("the daemon must adopt the boot rules, ran %q", c)
			}
		}
		if len(r.Rules[91]) != 1 || len(r.Rules6[91]) != 1 || !r.Steering() || d.Status().LastError != "" {
			t.Fatalf("after the daemon's start: %v / %v steering=%v err=%q", r.Rules[91], r.Rules6[91], r.Steering(), d.Status().LastError)
		}
		// Switching off leaves nothing of the tunnel behind.
		if err := d.SetTunnel(false, ""); err != nil {
			t.Fatal(err)
		}
		if len(r.Rules[91]) != 0 || len(r.Rules6[91]) != 0 || len(r.Rules[90]) != 0 {
			t.Errorf("rules left after off: %v / %v", r.Rules, r.Rules6)
		}
		for key := range r.Chains {
			if strings.Contains(key, "HOMENET") {
				t.Errorf("chain left after off: %s", key)
			}
		}
	}
}

func TestBootScriptLeavesTheRouterAloneWhenOff(t *testing.T) {
	for _, state := range []string{`{"enabled":false,"profile":"abcdefgh"}`, `{"enabled": false}`, ""} {
		b := newBoot(t, state)
		b.run()
		if _, err := os.Stat(b.state); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("state %q: start.sh ran ip commands: %q", state, b.router().Calls)
		}
	}
}
