// Command backpocket is Backpocket, the add-on for the ZTE U60 Pro. Its VPN part
// turns the LAN into a piece of the home network:
// LAN clients reach the internet through a WireGuard tunnel to the home router,
// with a kill switch, DNS through the tunnel and IPv6 blocked.
//
//	backpocket plan   -profile F   print what "up" would do, change nothing (any OS)
//	backpocket up     -profile F   bring the tunnel up (or repair it)
//	backpocket down                remove everything the tunnel created
//	backpocket status              print the live state as JSON
//	backpocket serve  -profile F   keep the chosen state, repair it, serve the page and API
//
// serve keeps its profiles next to the state file (profiles.json and
// profiles/<id>.conf). On the first start, F (the single profile of older
// versions) is imported as the active profile "Home"; F itself stays.
//
// serve also counts each Wi-Fi client's traffic (clients.json) and applies the
// owner's per-device speed limits (shaper.json), apart from the tunnel. Files
// next to the state file switch that part: CLIENTS_OFF turns it off entirely,
// SHAPER_DRY_RUN (like -shaper-dry-run) only logs the commands the limits
// would run.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.zx2c4.com/wireguard/wgctrl"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"

	"github.com/devXpro/backpocket/internal/auth"
	"github.com/devXpro/backpocket/internal/clients"
	"github.com/devXpro/backpocket/internal/daemon"
	"github.com/devXpro/backpocket/internal/install"
	"github.com/devXpro/backpocket/internal/layout"
	"github.com/devXpro/backpocket/internal/profiles"
	"github.com/devXpro/backpocket/internal/shaper"
	"github.com/devXpro/backpocket/internal/tunnel"
	"github.com/devXpro/backpocket/internal/wgconf"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	cmd := os.Args[1]
	if slices.Contains(install.Commands, cmd) {
		// The installer's commands (docs/router-cli.md): one JSON object on stdout, nothing else.
		logger := log.New(&lazyLog{path: filepath.Join(layout.Dir, layout.Log)}, "backpocket "+cmd+": ", log.LstdFlags)
		os.Exit(install.Main(os.Args[1:], install.Real(timeoutRunner{timeout: 10 * time.Second}, logger), os.Stdout))
	}
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	cfg := tunnel.Default()
	profilePath := fs.String("profile", "/data/backpocket/profile.conf", "WireGuard client profile exported by the home router (serve: imported once as \"Home\")")
	fs.StringVar(&cfg.LAN, "lan", cfg.LAN, "LAN bridge whose clients use the tunnel")
	fs.StringVar(&cfg.Iface, "iface", cfg.Iface, "WireGuard interface name")
	fs.IntVar(&cfg.MTU, "mtu", cfg.MTU, "tunnel MTU (the profile may lower it)")
	listen := fs.String("listen", "192.168.0.1:9191", "serve: LAN address for the page and API")
	statePath := fs.String("state", "/data/backpocket/state.json", "serve: where the on/off choice is kept")
	pidPath := fs.String("pidfile", "/data/backpocket/serve.pid", "serve: pid file")
	interval := fs.Duration("interval", 30*time.Second, "serve: repair interval")
	stale := fs.Duration("stale", 3*time.Minute, "serve: handshake age that triggers an endpoint re-resolve")
	shaperDryRun := fs.Bool("shaper-dry-run", false, "serve: log the speed limit commands instead of running them (also: a file SHAPER_DRY_RUN next to the state file)")
	if err := fs.Parse(os.Args[2:]); err != nil {
		os.Exit(2)
	}

	var err error
	switch cmd {
	case "plan":
		err = plan(cfg, *profilePath)
	case "up":
		err = up(cfg, *profilePath)
	case "down":
		tunnel.Down(execRunner{}, cfg)
	case "status":
		err = status(cfg)
	case "serve":
		err = serve(cfg, *profilePath, *statePath, *pidPath, *listen, *interval, *stale, *shaperDryRun)
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "backpocket:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: backpocket plan|up|down|status|serve [-profile FILE] [-lan br-lan] [-iface wg0] [-mtu 1380]")
	fmt.Fprintln(os.Stderr, "       backpocket version|selftest|selfcheck|hook install|hook remove|hook status|migrate|uninstall")
	os.Exit(2)
}

// lazyLog appends to the log file, opening it at the first write only, and
// only when its folder exists: the router commands log what they change
// next to the daemon's lines, and a read-only command creates nothing.
type lazyLog struct {
	path string
	f    *os.File
}

func (l *lazyLog) Write(p []byte) (int, error) {
	if l.f == nil {
		if !exists(filepath.Dir(l.path)) {
			return len(p), nil
		}
		f, err := os.OpenFile(l.path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
		if err != nil {
			return len(p), nil
		}
		l.f = f
	}
	return l.f.Write(p)
}

// serve runs until SIGTERM/SIGINT. Exiting leaves the tunnel as it is: with
// the tunnel on, the kill switch keeps holding LAN traffic.
func serve(cfg tunnel.Config, profilePath, statePath, pidPath, listen string, interval, stale time.Duration, shaperDryRun bool) error {
	logger := log.New(os.Stderr, "backpocket: ", log.LstdFlags)
	client, err := wgctrl.New()
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	dir := filepath.Dir(statePath)
	sessions := &auth.Sessions{Path: filepath.Join(dir, "sessions.json"), TTL: 30 * 24 * time.Hour, Now: time.Now}
	if err := sessions.Load(); err != nil {
		return err
	}
	store := &profiles.Store{Dir: filepath.Join(dir, "profiles"), MetaPath: filepath.Join(dir, "profiles.json"), Now: time.Now}
	d := &daemon.Daemon{
		Cfg: cfg, ProfilePath: profilePath, StatePath: statePath, Profiles: store,
		Runner: execRunner{}, Dev: client, Resolve: tunnel.ResolveUDP4,
		Now: time.Now, Stale: stale, Log: logger,
		Verifier: auth.StockVerifier{Runner: execRunner{}}, Sessions: sessions,
	}
	if err := d.Load(); err != nil {
		return err
	}
	clientsOn := !exists(filepath.Join(dir, "CLIENTS_OFF"))
	if clientsOn {
		setupClients(d, dir, logger, shaperDryRun || exists(filepath.Join(dir, "SHAPER_DRY_RUN")))
	} else {
		logger.Printf("CLIENTS_OFF found: no traffic counting, no speed limits")
	}
	if err := os.WriteFile(pidPath, []byte(strconv.Itoa(os.Getpid())+"\n"), 0o600); err != nil {
		return err
	}
	defer func() { _ = os.Remove(pidPath) }()

	srv := &http.Server{Addr: listen, Handler: d.Handler(listen), ReadHeaderTimeout: 5 * time.Second}
	stop := make(chan struct{})
	go d.Run(interval, stop)
	counted := make(chan struct{})
	if clientsOn {
		go func() { d.Clients.Run(stop); close(counted) }()
		go func() {
			select { // after the first station polls, so the shaper knows the Wi-Fi interfaces
			case <-time.After(5 * time.Second):
				d.Shaper.Run(stop)
			case <-stop:
			}
		}()
	} else {
		close(counted)
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	logger.Printf("serving http://%s (state %s)", listen, statePath)

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	select {
	case s := <-sig:
		logger.Printf("got %s, exiting; tunnel left as it is", s)
	case err = <-errc:
	}
	close(stop)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
	select { // the counters are saved on the way out; speed limits stay as they are
	case <-counted:
	case <-ctx.Done():
	}
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	return err
}

// setupClients adds the traffic counters and the speed limits to the daemon.
// They run in their own goroutines and never take the tunnel's lock.
func setupClients(d *daemon.Daemon, dir string, logger *log.Logger, dryRun bool) {
	runner := timeoutRunner{timeout: 10 * time.Second}
	tr := &clients.Tracker{Runner: runner, Path: filepath.Join(dir, "clients.json"), ARPPath: "/proc/net/arp",
		SysNet: "/sys/class/net", Now: time.Now, Log: logger}
	tr.Load()
	sh := &shaper.Shaper{Runner: runner, Log: logger, StatePath: filepath.Join(dir, "shaper.json"),
		Limits: tr.Limits, Ifaces: tr.Ifaces, TunnelOn: d.TunnelOn, Probe: shaper.ProbeDNS, Sleep: time.Sleep, DryRun: dryRun}
	sh.Load()
	if dryRun {
		logger.Printf("shaper: dry run, speed limit commands are only logged")
	}
	d.Clients, d.Shaper = tr, sh
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func loadProfile(path string) (*wgconf.Profile, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return wgconf.Parse(f)
}

func up(cfg tunnel.Config, path string) error {
	p, err := loadProfile(path)
	if err != nil {
		return err
	}
	if !p.FullTunnel() {
		fmt.Fprintln(os.Stderr, "backpocket: note: profile AllowedIPs lack 0.0.0.0/0; Backpocket uses a full tunnel anyway")
	}
	if !p.DNS.IsValid() {
		fmt.Fprintln(os.Stderr, "backpocket: warning: profile has no IPv4 DNS; LAN DNS stays on the router (leaks to the operator)")
	}
	client, err := wgctrl.New()
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	return tunnel.Up(execRunner{}, client, tunnel.ResolveUDP4, cfg, p)
}

func status(cfg tunnel.Config) error {
	client, err := wgctrl.New()
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	return printJSON(tunnel.GetStatus(execRunner{}, client, cfg, time.Now()))
}

// plan shows every command "up" would run on a clean router, with keys redacted.
func plan(cfg tunnel.Config, path string) error {
	p, err := loadProfile(path)
	if err != nil {
		return err
	}
	if err := printJSON(p.Summary()); err != nil {
		return err
	}
	fmt.Println("# commands on a clean router:")
	fake := func(endpoint string) (*net.UDPAddr, error) {
		fmt.Printf("resolve %s (udp4)\n", endpoint)
		return &net.UDPAddr{IP: net.IPv4(203, 0, 113, 1), Port: 51820}, nil
	}
	return tunnel.Up(dryRunner{}, dryDevice{}, fake, cfg, p)
}

func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

type execRunner struct{}

func (execRunner) Run(name string, args ...string) (string, error) {
	out, err := exec.Command(name, args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// timeoutRunner is execRunner with a deadline, for the counters and the
// limits: a stuck ubus or tc must not stall them for good.
type timeoutRunner struct{ timeout time.Duration }

func (r timeoutRunner) Run(name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), r.timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = time.Second // a grandchild holding the output pipe open cannot block us past the timeout
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// dryRunner prints commands and answers checks as on a clean router:
// chains, rules and the link do not exist yet, stock chains are empty.
type dryRunner struct{}

func (dryRunner) Run(name string, args ...string) (string, error) {
	line := name + " " + strings.Join(args, " ")
	switch {
	case strings.Contains(line, " -S HOMENET"), strings.Contains(line, " -C "), strings.Contains(line, " -D "),
		strings.HasPrefix(line, "ip link show"):
		return "", errors.New("missing") // checks and cleanups of absent things: not printed
	case strings.Contains(line, " -S "), line == "ip rule show":
		return "0:\tfrom all lookup local\n32766:\tfrom all lookup main", nil
	case strings.HasPrefix(line, "ip -o "):
		return "", nil // address listings: a clean router has none
	}
	fmt.Println(line)
	return "", nil
}

type dryDevice struct{}

func (dryDevice) ConfigureDevice(name string, c wgtypes.Config) error {
	peer := c.Peers[0]
	fmt.Printf("wg set %s private-key <redacted> peer %s preshared-key %s endpoint %s allowed-ips %s persistent-keepalive %s\n",
		name, peer.PublicKey, map[bool]string{true: "<redacted>", false: "none"}[peer.PresharedKey != nil],
		peer.Endpoint, &peer.AllowedIPs[0], *peer.PersistentKeepaliveInterval)
	return nil
}

func (dryDevice) Device(string) (*wgtypes.Device, error) { return nil, errors.New("dry run") }
