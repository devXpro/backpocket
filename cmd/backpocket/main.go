// Command backpocket is Backpocket, the add-on for the ZTE U60 Pro. Its VPN part
// turns the LAN into a piece of the home network:
// LAN clients reach the internet through a WireGuard tunnel to the home router,
// with a kill switch, DNS through the tunnel and IPv6 blocked.
//
//	backpocket plan   -profile F   print what "up" would do, change nothing (any OS)
//	backpocket up     -profile F   bring the tunnel up (or repair it)
//	backpocket down                remove everything the tunnel created
//	backpocket status              print the live state as JSON
//	backpocket serve  -dir D       keep the chosen state, repair it, serve the page and API
//
// and the installer's commands (docs/router-cli.md): version, selftest,
// selfcheck, hook, migrate, uninstall.
//
// serve keeps everything in D (/data/backpocket): the state, the profiles
// (profiles.json and profiles/<id>.conf), the sessions. On the first start,
// D/profile.conf (the single profile of older versions) is imported as the
// active profile "Home"; the file itself stays.
//
// serve also counts each Wi-Fi client's traffic (clients.json) and applies the
// owner's per-device speed limits (shaper.json), apart from the tunnel. Files
// in D switch that part: CLIENTS_OFF turns it off entirely, SHAPER_DRY_RUN
// (like -shaper-dry-run) only logs the commands the limits would run.
//
// deploy/start.sh runs serve and restarts it. Once serve answers on its port
// and finished its start-up it is healthy: it clears the launcher's count of
// failed boots and confirms an update. A start-up that is not healthy after
// 90 seconds leaves a note that the next boot counts, in case it hangs until a
// restart; one that takes more than 100 seconds ends with an error, so the
// launcher's guards see it.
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
	"sync"
	"syscall"
	"time"

	_ "golang.org/x/crypto/x509roots/fallback" // CA roots only if the router's own bundle is missing
	"golang.zx2c4.com/wireguard/wgctrl"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"

	"github.com/devXpro/backpocket/internal/auth"
	"github.com/devXpro/backpocket/internal/buildinfo"
	"github.com/devXpro/backpocket/internal/clients"
	"github.com/devXpro/backpocket/internal/daemon"
	"github.com/devXpro/backpocket/internal/device"
	"github.com/devXpro/backpocket/internal/install"
	"github.com/devXpro/backpocket/internal/layout"
	"github.com/devXpro/backpocket/internal/profiles"
	"github.com/devXpro/backpocket/internal/shaper"
	"github.com/devXpro/backpocket/internal/tunnel"
	"github.com/devXpro/backpocket/internal/update"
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
	dir := fs.String("dir", layout.Dir, "Backpocket's folder: state, profiles, counters, the log")
	profilePath := fs.String("profile", "", "WireGuard client profile exported by the home router (default DIR/profile.conf; serve imports it once as \"Home\")")
	fs.StringVar(&cfg.LAN, "lan", cfg.LAN, "LAN bridge whose clients use the tunnel")
	fs.StringVar(&cfg.Iface, "iface", cfg.Iface, "WireGuard interface name")
	fs.IntVar(&cfg.MTU, "mtu", cfg.MTU, "tunnel MTU (the profile may lower it)")
	listen := fs.String("listen", "", "serve: a fixed address for the page and API (default: br-lan's IPv4 address, port 9191, followed when it changes)")
	interval := fs.Duration("interval", 30*time.Second, "serve: repair interval")
	stale := fs.Duration("stale", 3*time.Minute, "serve: handshake age that triggers an endpoint re-resolve")
	shaperDryRun := fs.Bool("shaper-dry-run", false, "serve: log the speed limit commands instead of running them (also: a file SHAPER_DRY_RUN in DIR)")
	if err := fs.Parse(os.Args[2:]); err != nil {
		os.Exit(2)
	}
	if *profilePath == "" {
		*profilePath = filepath.Join(*dir, "profile.conf")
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
		err = serve(cfg, *dir, *profilePath, *listen, *interval, *stale, *shaperDryRun)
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
	fmt.Fprintln(os.Stderr, "       backpocket version|selftest|selfcheck|hook install [--fresh]|hook remove|hook status|migrate|uninstall")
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

// The start-up's bounds: a build not healthy after slowStart leaves the
// slow-start note (startWatch), and one that cannot get healthy within
// startupLimit exits with an error, so the launcher's guards count it.
const (
	slowStart    = 90 * time.Second
	startupLimit = 100 * time.Second
)

// serve runs until SIGTERM/SIGINT. Exiting leaves the tunnel as it is (with
// the tunnel on, the kill switch keeps holding LAN traffic) and the speed
// limits too, unless the folder holds STOP: then it undoes the tunnel, the
// limits and the accelerator on its way out (uninstall, or the owner's stop).
func serve(cfg tunnel.Config, dir, profilePath, listen string, interval, stale time.Duration, shaperDryRun bool) error {
	logger := log.New(os.Stderr, "backpocket: ", log.LstdFlags)
	version, commit := buildinfo.Get()
	logger.Printf("Backpocket %s (%s) starting", version, commit)
	// Whatever hangs below, this note tells the next boot about a start that
	// never got healthy.
	watch := watchStart(dir, version, slowStart, logger)
	defer watch.stop()
	// A start-up that hangs before the main loop below can end it ends here,
	// so the launcher's guards count it.
	hang := time.AfterFunc(startupLimit+30*time.Second, func() {
		logger.Printf("start-up hangs, exiting")
		os.Exit(3)
	})
	defer hang.Stop()
	client, err := wgctrl.New()
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	statePath, pidPath := filepath.Join(dir, "state.json"), filepath.Join(dir, layout.PIDFile)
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
	quit := make(chan string, 2) // "update": the new build is in place; "uninstall": the owner removes Backpocket
	leave := func(why string) {
		select {
		case quit <- why:
		default:
		}
	}
	updater, err := setupSystem(d, dir, version, commit, logger, leave)
	if err != nil {
		return err
	}
	if err := os.WriteFile(pidPath, []byte(strconv.Itoa(os.Getpid())+"\n"), 0o600); err != nil {
		return err
	}
	defer func() { _ = os.Remove(pidPath) }()

	stop := make(chan struct{})
	applied, watched, counted, shaped := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	// The saved state first, whatever the page does. The applied marker says it worked (diagnostics; the
	// launcher decides from the live rules when it gives up).
	go func() {
		if err := d.Start(); err == nil {
			if err := writeMarker(layout.MarkerDir, layout.AppliedMarker, version+"\n"); err != nil {
				logger.Printf("marker: %v", err)
			}
		}
		close(applied)
		d.Watch(interval, stop)
		close(watched)
	}()
	page := &pageServer{every: 30 * time.Second, retry: 3 * time.Second, log: logger,
		want: func() string { return lanAddr(timeoutRunner{timeout: 5 * time.Second}) }}
	if listen != "" {
		page.want = func() string { return listen }
	}
	srv := &http.Server{Handler: d.HandlerFor(page.hostOK), ReadHeaderTimeout: 5 * time.Second}
	page.srv = srv
	bound := make(chan struct{})
	go page.run(stop, bound)
	if clientsOn {
		go func() { d.Clients.Run(stop); close(counted) }()
		go func() {
			defer close(shaped)
			select { // after the first station polls, so the shaper knows the Wi-Fi interfaces
			case <-time.After(5 * time.Second):
				d.Shaper.Run(stop)
			case <-stop:
			}
		}()
	} else {
		close(counted)
		close(shaped)
	}
	go updater.Run(stop)
	logger.Printf("started (folder %s)", dir)

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	deadline := time.NewTimer(startupLimit)
	defer deadline.Stop()
	// An update is confirmed only after ConfirmAfter of healthy uptime without a break; until then the
	// launcher still rolls it back if it keeps failing.
	var confirm *time.Timer
	why := ""
	for running, isApplied, isBound := true, false, false; running; {
		select {
		case <-applied:
			applied, isApplied = nil, true
		case <-bound:
			bound, isBound = nil, true
		case <-deadline.C:
			err = fmt.Errorf("start-up did not finish within %s", startupLimit)
			running = false
		case s := <-sig:
			logger.Printf("got %s, exiting", s)
			running = false
		case why = <-quit:
			logger.Printf("exiting for the %s", why)
			running = false
		}
		if running && isApplied && isBound && confirm == nil { // serving and the saved state applied: healthy
			deadline.Stop()
			hang.Stop()
			watch.healthy() // neither this boot nor the ones before it count as failed
			if err := writeMarker(layout.MarkerDir, layout.HealthyMarker, version+"\n"); err != nil {
				logger.Printf("marker: %v", err)
			}
			updater.Started() // takes in the launcher's notes
			confirm = time.AfterFunc(update.ConfirmAfter, updater.Confirm)
			logger.Printf("healthy: %s serves its page and its start-up is done", version)
		}
	}
	hang.Stop() // the shutdown below may take its time (STOP waits for the loops)
	if confirm != nil {
		confirm.Stop() // a build that stops before ConfirmAfter stays unconfirmed
	}
	close(stop)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
	select { // the counters are saved on the way out
	case <-counted:
	case <-ctx.Done():
	}
	switch {
	case why == "uninstall":
		waitFor(20*time.Second, watched, shaped) // no repair may run while everything goes
		res, err := install.Real(timeoutRunner{timeout: 10 * time.Second}, logger).Uninstall()
		logger.Printf("uninstall: removed %v (%v)", res.Removed, err)
		return nil // the folder is gone; the launcher was stopped
	case exists(filepath.Join(dir, layout.Stop)):
		logger.Printf("STOP found: undoing the tunnel, the speed limits and the accelerator")
		waitFor(20*time.Second, watched, shaped)
		install.Teardown(timeoutRunner{timeout: 10 * time.Second}, logger, filepath.Join(dir, layout.ShaperState))
	default:
		logger.Printf("exiting; the tunnel and the speed limits stay as they are")
	}
	return err
}

// setupSystem adds the version, the updater and the uninstall to the daemon.
func setupSystem(d *daemon.Daemon, dir, version, commit string, logger *log.Logger, leave func(string)) (*update.Updater, error) {
	keys, err := update.ParseKeys(update.TrustedKeys)
	if err != nil {
		return nil, err
	}
	dev := deviceInfo(timeoutRunner{timeout: 10 * time.Second})
	u := &update.Updater{
		Dir: dir, API: update.DefaultAPI, Client: &http.Client{CheckRedirect: update.RequireHTTPS}, Keys: keys,
		Current: version, Model: func() string { return dev().Model }, Now: time.Now, Log: logger,
		Selftest: selftestBinary, Free: freeSpace,
		Exit: func() { leave("update") },
	}
	u.Load()
	d.System = &daemon.System{
		Version: version, Commit: commit, Started: time.Now(), Updater: u, Device: dev,
		Hook: func() string {
			rc, err := os.ReadFile("/etc/rc.local")
			if err != nil {
				return install.HookAbsent
			}
			return install.HookState(rc)
		},
		RouterUptime: routerUptime,
		Uninstall: func() (bool, error) {
			_, hookLeft, err := install.Real(timeoutRunner{timeout: 10 * time.Second}, logger).Unhook()
			if err != nil {
				return false, err
			}
			leave("uninstall")
			return hookLeft, nil
		},
	}
	return u, nil
}

// deviceInfo reads the model and firmware once; while ubus does not answer
// (right after a boot) it asks again, at most once a minute.
func deviceInfo(r device.Runner) func() device.Info {
	var (
		mu   sync.Mutex
		info device.Info
		ok   bool
		last time.Time
	)
	return func() device.Info {
		mu.Lock()
		defer mu.Unlock()
		if !ok && time.Since(last) > time.Minute {
			last = time.Now()
			if i, err := device.Read(r); err == nil {
				info, ok = i, true
			}
		}
		return info
	}
}

// routerUptime reads the seconds since the router booted.
func routerUptime() int64 {
	b, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return 0
	}
	f, _, _ := strings.Cut(string(b), ".")
	n, _ := strconv.ParseInt(strings.TrimSpace(f), 10, 64)
	return n
}

// selftestBinary runs a downloaded build's self-test and returns the
// version it reports.
func selftestBinary(bin string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "selftest").Output()
	if err != nil {
		return "", err
	}
	var r struct {
		OK      bool   `json:"ok"`
		Version string `json:"version"`
	}
	if json.Unmarshal(out, &r) != nil || !r.OK {
		return "", fmt.Errorf("unexpected answer %q", out)
	}
	return r.Version, nil
}

// freeSpace returns the bytes free to us on dir's filesystem.
func freeSpace(dir string) (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return int64(uint64(st.Bavail) * uint64(st.Bsize)), nil
}

// waitFor waits until every channel is closed, at most limit.
func waitFor(limit time.Duration, chans ...chan struct{}) {
	timeout := time.After(limit)
	for _, c := range chans {
		select {
		case <-c:
		case <-timeout:
			return
		}
	}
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
