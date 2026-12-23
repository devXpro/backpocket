// Package shaper applies per-device speed limits with tc on the router's
// Wi-Fi interfaces: download (router → device) with an htb root on each Wi-Fi
// interface and a u32 filter on the destination MAC; upload (device → router)
// with an ingress qdisc whose u32 filter on the source MAC sets the priority
// and redirects to an unused ifb, where an htb root picks the class by it.
//
// Safety rules: it touches only the Wi-Fi interfaces' root and ingress qdiscs
// and an ifb nobody uses (root qdisc noop), never br-lan or the WAN (the
// firmware's own QoS lives there) and never skb marks (mwan3 uses them). It
// steps aside while the firmware's QoS is on. Nothing it does survives a
// reboot, and a change that breaks the router's connectivity is undone.
package shaper

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/devXpro/backpocket/internal/atomicfile"
	"github.com/devXpro/backpocket/internal/clients"
)

// Limits per direction in kbit/s (0 = unlimited).
const (
	MinKbps = 100
	MaxKbps = 1_000_000
	// OwnMinKbps is the floor for the device that sets the limit (the app's iPhone, the page's browser).
	OwnMinKbps = 500
)

// Timings.
const (
	ReconcileEvery = 10 * time.Second
	watchChecks    = 3
	watchEvery     = 10 * time.Second
	maxBackoff     = 30 // reconciles (5 min) between retries of a failed re-apply
)

// States and pause reasons, as the API shows them.
const (
	StateOff    = "off"
	StateActive = "active"
	StatePaused = "paused"

	ReasonStockLimit  = "stock_limit"
	ReasonPowerSaving = "power_saving"
	ReasonApplyFailed = "apply_failed"
)

var ifbs = []string{"ifb0", "ifb1"}

// Runner runs a command and returns its combined output.
type Runner interface {
	Run(name string, args ...string) (string, error)
}

// Status is the shaper's state for the API.
type Status struct {
	State       string `json:"state"`
	Reason      string `json:"reason,omitempty"`
	Accelerator bool   `json:"accelerator"` // the hardware path is on
}

// Shaper keeps the tc rules in line with the saved limits. Set the fields,
// call Load, then Run in its own goroutine.
type Shaper struct {
	Runner    Runner
	Log       *log.Logger
	StatePath string                          // /data/backpocket/shaper.json
	Limits    func() map[string]clients.Limit // the saved limits by MAC
	Ifaces    func() []string                 // the Wi-Fi interfaces
	TunnelOn  func() bool                     // Backpocket's tunnel is on: LAN traffic already uses the CPU path
	Probe     func() error                    // connectivity check (ProbeDNS on the router)
	Sleep     func(time.Duration)
	DryRun    bool // log the commands that would change something, run only the reads

	once   sync.Once
	kick   chan struct{}
	retry  atomic.Bool
	mu     sync.Mutex
	status Status

	// owned by the Run goroutine
	applied  string // signature of the limits now applied; "" = none
	failed   string // signature of an owner's change whose apply failed; retried only after the next change
	retryIn  int    // reconciles to wait before retrying a failed re-apply of unchanged limits
	backoff  int    // the next wait, doubling up to maxBackoff
	ownAccel bool   // Backpocket switched the accelerator off
	dryAccel *bool  // dry run: what the accelerator would be
	errOnce  string
}

// persisted is shaper.json. The key keeps the old name so state moved from
// /data/homenet reads the same.
type persisted struct {
	AcceleratorOff bool `json:"accelerator_off_by_homenet"`
}

func (s *Shaper) init() {
	s.once.Do(func() {
		s.kick = make(chan struct{}, 1)
		s.status = Status{State: StateOff, Accelerator: true}
	})
}

// Load reads whether Backpocket switched the accelerator off before a restart,
// so it can switch it back on later. Errors only cost that memory.
func (s *Shaper) Load() {
	s.init()
	b, err := os.ReadFile(s.StatePath)
	if err != nil {
		return
	}
	var p persisted
	if json.Unmarshal(b, &p) == nil {
		s.ownAccel = p.AcceleratorOff
	}
}

// Cleanup removes Backpocket's rules from every Wi-Fi interface (wlan*) and
// ifb, and switches the accelerator back on if Backpocket switched it off
// (any of the state files says so; the first one is updated). It is for a
// stop or an uninstall, when Run no longer runs. Stock qdiscs are left
// alone, and nothing happens when there is nothing of ours.
func Cleanup(r Runner, logger *log.Logger, statePaths ...string) {
	s := &Shaper{Runner: r, Log: logger}
	for i, p := range statePaths {
		if i == 0 {
			s.StatePath = p
		}
		var st persisted
		if b, err := os.ReadFile(p); err == nil && json.Unmarshal(b, &st) == nil && st.AcceleratorOff {
			s.ownAccel = true
		}
	}
	if qd, err := s.qdiscs(); err != nil {
		logger.Printf("shaper: cleanup: cannot read qdiscs: %v", err)
	} else {
		var wifi []string
		for dev := range qd {
			if strings.HasPrefix(dev, "wlan") {
				wifi = append(wifi, dev)
			}
		}
		slices.Sort(wifi)
		if ours(qd, wifi) {
			s.teardown(qd, wifi)
			logger.Printf("shaper: speed limit rules removed")
		}
	}
	s.restoreAccel(s.accelOn())
}

// Status returns the state of the last reconcile.
func (s *Shaper) Status() Status {
	s.init()
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status
}

// Kick asks for a reconcile now. owner = the owner changed a limit: a failed
// apply is tried again.
func (s *Shaper) Kick(owner bool) {
	s.init()
	if owner {
		s.retry.Store(true)
	}
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

// Run reconciles at once, every ReconcileEvery and on every Kick, until stop
// is closed. A panic is logged and the loop goes on.
func (s *Shaper) Run(stop <-chan struct{}) {
	s.init()
	t := time.NewTicker(ReconcileEvery)
	defer t.Stop()
	for {
		s.safeReconcile()
		select {
		case <-stop:
			return
		case <-t.C:
		case <-s.kick:
		}
	}
}

func (s *Shaper) safeReconcile() {
	defer func() {
		if p := recover(); p != nil {
			s.Log.Printf("shaper: panic: %v", p)
		}
	}()
	s.Reconcile()
}

// Reconcile brings the rules and the accelerator to what the limits need.
func (s *Shaper) Reconcile() {
	s.init()
	if s.retry.Swap(false) {
		s.failed, s.retryIn, s.backoff = "", 0, 0
	}
	qd, err := s.qdiscs()
	if err != nil {
		s.logOnce("shaper: cannot read qdiscs: %v", err)
		return
	}
	accel := s.accelOn()
	ifaces := existing(s.Ifaces(), qd)
	limits := s.Limits()

	if reason := s.firmwareQoS(); reason != "" {
		if ours(qd, s.Ifaces()) {
			s.Log.Printf("shaper: the router's own QoS is on (%s): removing Backpocket's limits", reason)
			s.teardown(qd, s.Ifaces())
		}
		s.applied = ""
		s.setOwnAccel(false) // the firmware owns the accelerator now
		s.setStatus(Status{State: StatePaused, Reason: reason, Accelerator: accel})
		return
	}
	if len(limits) == 0 {
		if ours(qd, s.Ifaces()) {
			s.teardown(qd, s.Ifaces())
			s.Log.Printf("shaper: no limits left, rules removed")
		}
		s.applied = ""
		accel = s.restoreAccel(accel)
		s.setStatus(Status{State: StateOff, Accelerator: accel})
		return
	}
	p := newPlan(limits)
	sig := p.signature()
	if sig == s.failed {
		s.setStatus(Status{State: StatePaused, Reason: ReasonApplyFailed, Accelerator: accel})
		return
	}
	if s.retryIn > 0 && sig == s.applied {
		s.retryIn--
		s.setStatus(Status{State: StatePaused, Reason: ReasonApplyFailed, Accelerator: accel})
		return
	}
	accelOff := !s.TunnelOn()
	owner := sig != s.applied
	rules := sig != s.applied || !s.DryRun && !p.present(qd, ifaces) // rules to (re)build
	changed := sig != s.applied || (accelOff && accel)               // an owner's change or the accelerator going off
	if !rules && !changed {
		if !accelOff {
			accel = s.restoreAccel(accel)
		}
		s.setStatus(Status{State: StateActive, Accelerator: accel})
		return
	}

	okBefore := changed && s.Probe() == nil
	switch {
	case sig != s.applied:
		s.Log.Printf("shaper: applying limits for %d device(s) on %v (internet before: %v)", len(limits), ifaces, okBefore)
	case rules:
		s.Log.Printf("shaper: rules missing on %v (Wi-Fi or WAN restart?), applying them again", ifaces)
	}
	if rules {
		err = s.apply(p, qd, ifaces)
	}
	if err == nil {
		if accelOff && accel {
			err = s.setAccel(false)
			if err == nil {
				accel = false
				s.setOwnAccel(true)
			}
		} else if !accelOff {
			accel = s.restoreAccel(accel)
		}
	}
	if err == nil && okBefore && !s.watch() {
		err = errors.New("the internet stopped answering after the change")
	}
	if err != nil {
		if qd2, qerr := s.qdiscs(); qerr == nil {
			s.teardown(qd2, s.Ifaces())
		}
		accel = s.restoreAccel(s.accelOn())
		if owner {
			// The owner's change broke something: wait for the next change.
			s.Log.Printf("shaper: apply failed, limits paused until the next change: %v", err)
			s.applied, s.failed = "", sig
		} else {
			// The same limits worked before (a Wi-Fi restart raced us, a flaky link): try again later.
			s.backoff = min(max(2*s.backoff, 1), maxBackoff)
			s.retryIn = s.backoff
			s.Log.Printf("shaper: re-applying failed, limits paused, retrying in %s: %v", time.Duration(s.backoff)*ReconcileEvery, err)
		}
		s.setStatus(Status{State: StatePaused, Reason: ReasonApplyFailed, Accelerator: accel})
		return
	}
	s.applied, s.retryIn, s.backoff = sig, 0, 0
	s.setStatus(Status{State: StateActive, Accelerator: accel})
}

// watch re-checks connectivity up to watchChecks times over 30 s.
func (s *Shaper) watch() bool {
	for range watchChecks {
		s.Sleep(watchEvery)
		if s.Probe() == nil {
			return true
		}
	}
	return false
}

func (s *Shaper) setStatus(st Status) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st != s.status {
		s.Log.Printf("shaper: state %s %s, accelerator on: %v", st.State, st.Reason, st.Accelerator)
	}
	s.status = st
}

func (s *Shaper) logOnce(format string, args ...any) {
	if msg := fmt.Sprintf(format, args...); msg != s.errOnce {
		s.errOnce = msg
		s.Log.Print(msg)
	}
}

// read runs a command that changes nothing.
func (s *Shaper) read(name string, args ...string) (string, error) {
	return s.Runner.Run(name, args...)
}

// write runs a command that changes something; a dry run only logs it.
func (s *Shaper) write(name string, args ...string) error {
	if s.DryRun {
		s.Log.Printf("shaper dry run: %s %s", name, strings.Join(args, " "))
		return nil
	}
	out, err := s.Runner.Run(name, args...)
	if err != nil {
		return fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, out)
	}
	return nil
}

func (s *Shaper) uci(key string) string {
	out, err := s.read("uci", "-q", "get", key)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

// firmwareQoS returns why the firmware's own QoS is on, "" when it is off.
func (s *Shaper) firmwareQoS() string {
	switch {
	case s.uci("zwrt_zte_mc.power.power_saver_mode") == "1":
		return ReasonPowerSaving
	case s.uci("zwrt_router.qos.total_limit_switch") == "1", s.uci("zwrt_router.qos.st_total_limit_switch") == "1":
		return ReasonStockLimit
	}
	return ""
}

func (s *Shaper) accelOn() bool {
	if s.DryRun && s.dryAccel != nil {
		return *s.dryAccel
	}
	return s.uci("zwrt_router.tmp_router.close_ipa_acce") != "1"
}

// setAccel switches the hardware path with the firmware's own function
// (X75: ipacm to software or hardware, no reboot).
func (s *Shaper) setAccel(on bool) error {
	arg := map[bool]string{true: "on", false: "off"}[on]
	s.Log.Printf("shaper: accelerator %s", arg)
	if err := s.write("sh", "-c", ". /sbin/router_common.sh; accelate_modem_proc "+arg); err != nil {
		return err
	}
	if s.DryRun {
		s.dryAccel = &on
	}
	return nil
}

// restoreAccel switches the accelerator back on if Backpocket switched it off.
func (s *Shaper) restoreAccel(accel bool) bool {
	if !s.ownAccel {
		return accel
	}
	if !accel {
		if err := s.setAccel(true); err != nil {
			s.Log.Printf("shaper: %v", err)
			return accel
		}
		accel = true
	}
	s.setOwnAccel(false)
	return accel
}

func (s *Shaper) setOwnAccel(v bool) {
	if s.ownAccel == v {
		return
	}
	s.ownAccel = v
	if s.DryRun {
		return
	}
	b, _ := json.Marshal(persisted{AcceleratorOff: v})
	if err := atomicfile.Write(s.StatePath, append(b, '\n'), 0o600); err != nil {
		s.Log.Printf("shaper: save %s: %v", s.StatePath, err)
	}
}

// qdisc is one line of `tc qdisc show`.
type qdisc struct{ kind, handle, parent string } // parent "root" for the root

// qdiscs reads every device's qdiscs.
func (s *Shaper) qdiscs() (map[string][]qdisc, error) {
	out, err := s.read("tc", "qdisc", "show")
	if err != nil {
		return nil, err
	}
	return parseQdiscs(out), nil
}

func parseQdiscs(out string) map[string][]qdisc {
	m := map[string][]qdisc{}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 5 || f[0] != "qdisc" || f[3] != "dev" {
			continue
		}
		q := qdisc{kind: f[1], handle: f[2]}
		if len(f) > 5 {
			q.parent = f[5]
			if f[5] == "parent" && len(f) > 6 {
				q.parent = f[6]
			}
		}
		m[f[4]] = append(m[f[4]], q)
	}
	return m
}

func has(qs []qdisc, kind, handle, parent string) bool {
	return slices.Contains(qs, qdisc{kind, handle, parent})
}

func root(qs []qdisc) qdisc {
	for _, q := range qs {
		if q.parent == "root" {
			return q
		}
	}
	return qdisc{}
}

func ownsRoot(qs []qdisc) bool { return has(qs, "htb", "1:", "root") }
func ownsIngress(qs []qdisc) bool {
	return slices.ContainsFunc(qs, func(q qdisc) bool { return q.kind == "ingress" })
}
func ownsIFB(qs []qdisc) bool { return has(qs, "htb", "2:", "root") }

// existing keeps the Wi-Fi interfaces that exist now.
func existing(names []string, qd map[string][]qdisc) []string {
	var out []string
	for _, n := range names {
		if _, ok := qd[n]; ok {
			out = append(out, n)
		}
	}
	return out
}

// ours reports whether any of Backpocket's rules exist.
func ours(qd map[string][]qdisc, wifi []string) bool {
	for _, n := range wifi {
		if ownsRoot(qd[n]) || ownsIngress(qd[n]) {
			return true
		}
	}
	return slices.ContainsFunc(ifbs, func(n string) bool { return ownsIFB(qd[n]) })
}

// teardown removes Backpocket's rules: the ingress redirects first, then the
// roots, then the ifb goes down and back to noop. Errors are logged.
func (s *Shaper) teardown(qd map[string][]qdisc, wifi []string) {
	try := func(name string, args ...string) {
		if err := s.write(name, args...); err != nil {
			s.Log.Printf("shaper: teardown: %v", err)
		}
	}
	for _, n := range wifi {
		if ownsIngress(qd[n]) {
			try("tc", "qdisc", "del", "dev", n, "ingress")
		}
	}
	for _, n := range wifi {
		if ownsRoot(qd[n]) {
			try("tc", "qdisc", "del", "dev", n, "root")
		}
	}
	for _, n := range ifbs {
		if ownsIFB(qd[n]) {
			try("ip", "link", "set", "dev", n, "down")
			try("tc", "qdisc", "del", "dev", n, "root")
		}
	}
}

// pickIFB returns Backpocket's ifb, else an unused one. The kernel never lists a
// device's built-in noop root in `tc qdisc show` (checked on the router), so an
// unused ifb is one with no qdisc listed there whose `ip -o link show` says
// "qdisc noop".
func (s *Shaper) pickIFB(qd map[string][]qdisc) (string, error) {
	for _, n := range ifbs {
		if ownsIFB(qd[n]) {
			return n, nil
		}
	}
	for _, n := range ifbs {
		if len(qd[n]) > 0 {
			continue
		}
		if out, err := s.read("ip", "-o", "link", "show", "dev", n); err == nil && strings.Contains(out, " qdisc noop ") {
			return n, nil
		}
	}
	return "", errors.New("no unused ifb (ifb0 and ifb1 are missing or in use)")
}

// rule is one device's limit in one direction.
type rule struct {
	mac   net.HardwareAddr
	minor int // class minor, the same for both directions of a device
	kbps  int
}

type plan struct{ down, up []rule }

func newPlan(limits map[string]clients.Limit) plan {
	macs := make([]string, 0, len(limits))
	for m := range limits {
		macs = append(macs, m)
	}
	slices.Sort(macs)
	var p plan
	for i, m := range macs {
		hw, err := net.ParseMAC(m)
		if err != nil || len(hw) != 6 {
			continue
		}
		l := limits[m]
		if l.DownKbps > 0 {
			p.down = append(p.down, rule{hw, i + 1, l.DownKbps})
		}
		if l.UpKbps > 0 {
			p.up = append(p.up, rule{hw, i + 1, l.UpKbps})
		}
	}
	return p
}

func (p plan) signature() string {
	var b strings.Builder
	for _, r := range p.down {
		fmt.Fprintf(&b, "d %s %d %d;", r.mac, r.minor, r.kbps)
	}
	for _, r := range p.up {
		fmt.Fprintf(&b, "u %s %d %d;", r.mac, r.minor, r.kbps)
	}
	return b.String()
}

// present reports whether the qdiscs the plan needs are all in place (a
// Wi-Fi restart recreates the interfaces without them).
func (p plan) present(qd map[string][]qdisc, wifi []string) bool {
	for _, n := range wifi {
		if len(p.down) > 0 && !ownsRoot(qd[n]) || len(p.up) > 0 && !ownsIngress(qd[n]) {
			return false
		}
	}
	return len(p.up) == 0 || slices.ContainsFunc(ifbs, func(n string) bool { return ownsIFB(qd[n]) })
}

func classid(major, minor int) string { return fmt.Sprintf("%d:%x", major, minor) }

func hex(b ...byte) string {
	var s strings.Builder
	s.WriteString("0x")
	for _, x := range b {
		fmt.Fprintf(&s, "%02x", x)
	}
	return s.String()
}

func rate(kbps int) string { return strconv.Itoa(kbps) + "kbit" }

// classCmds is one htb class at a fixed rate with its own leaf queue. Measured
// on the router (2026-12-23) with tc's defaults: a 5 Mbit/s class gave 3.3 and a
// 2 Mbit/s one 1.4, because the burst was 1600 bytes and the leaf queue took the
// device's txqueuelen (3000 packets on Wi-Fi, seconds of delay at a few Mbit/s;
// 32 on an ifb, drops). So: a burst of 10 ms at the rate (at least 15 KB, so the
// Wi-Fi driver can still aggregate) and a pfifo of about 100 ms (at least 30
// packets of 1500 bytes; below 1 Mbit/s at least 10, else 30 packets would mean
// seconds of delay: 3.6 s at 100 kbit/s).
func classCmds(dev string, major, minor, kbps int) [][]string {
	burst := strconv.Itoa(max(15000, kbps*10/8)) + "b"
	floor := 30
	if kbps < 1000 {
		floor = 10
	}
	return [][]string{
		{"tc", "class", "add", "dev", dev, "parent", strconv.Itoa(major) + ":", "classid", classid(major, minor),
			"htb", "rate", rate(kbps), "ceil", rate(kbps), "burst", burst, "cburst", burst},
		{"tc", "qdisc", "add", "dev", dev, "parent", classid(major, minor), "handle", fmt.Sprintf("%x:", 0x100+minor),
			"pfifo", "limit", strconv.Itoa(max(floor, kbps/120))},
	}
}

// Commands returns the commands that build the plan from scratch on the given
// interfaces, using ifb for upload (empty when there is none).
func (p plan) commands(wifi []string, ifb string) [][]string {
	var cmds [][]string
	add := func(args ...string) { cmds = append(cmds, args) }
	if len(p.up) > 0 {
		add("tc", "qdisc", "replace", "dev", ifb, "root", "handle", "2:", "htb")
		for _, r := range p.up {
			cmds = append(cmds, classCmds(ifb, 2, r.minor, r.kbps)...)
		}
		add("ip", "link", "set", "dev", ifb, "up")
	}
	for _, n := range wifi {
		if len(p.down) > 0 {
			add("tc", "qdisc", "replace", "dev", n, "root", "handle", "1:", "htb")
			for _, r := range p.down {
				cmds = append(cmds, classCmds(n, 1, r.minor, r.kbps)...)
				// Destination MAC: bytes 0-5 of the Ethernet header, 14 bytes before the network header.
				add("tc", "filter", "add", "dev", n, "parent", "1:", "protocol", "all", "prio", "10", "u32",
					"match", "u16", hex(r.mac[0:2]...), "0xffff", "at", "-14",
					"match", "u32", hex(r.mac[2:6]...), "0xffffffff", "at", "-12",
					"flowid", classid(1, r.minor))
			}
		}
		if len(p.up) > 0 {
			add("tc", "qdisc", "add", "dev", n, "handle", "ffff:", "ingress")
			for _, r := range p.up {
				// Source MAC: bytes 6-11 of the Ethernet header.
				add("tc", "filter", "add", "dev", n, "parent", "ffff:", "protocol", "all", "prio", "10", "u32",
					"match", "u32", hex(r.mac[0:4]...), "0xffffffff", "at", "-8",
					"match", "u16", hex(r.mac[4:6]...), "0xffff", "at", "-4",
					"action", "skbedit", "priority", classid(2, r.minor), "pipe",
					"action", "mirred", "egress", "redirect", "dev", ifb)
			}
		}
	}
	return cmds
}

// apply rebuilds Backpocket's rules from scratch: the old ones go, then the ifb
// (so no redirect ever points to a missing class), then each interface.
func (s *Shaper) apply(p plan, qd map[string][]qdisc, wifi []string) error {
	ifb := ""
	if len(p.up) > 0 {
		var err error
		if ifb, err = s.pickIFB(qd); err != nil {
			return err
		}
	}
	s.teardown(qd, s.Ifaces())
	for _, c := range p.commands(wifi, ifb) {
		if err := s.write(c[0], c[1:]...); err != nil {
			return err
		}
	}
	return nil
}

// ProbeDNS sends one DNS query to 1.1.1.1:53 over UDP and waits up to 2 s for
// any answer: the router's own connectivity check.
func ProbeDNS() error {
	c, err := net.DialTimeout("udp4", "1.1.1.1:53", 2*time.Second)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	var id [2]byte
	_, _ = rand.Read(id[:])
	q := append(id[:], 0x01, 0x00, 0, 1, 0, 0, 0, 0, 0, 0) // recursion desired, one question
	q = append(q, 3, 'o', 'n', 'e', 3, 'o', 'n', 'e', 3, 'o', 'n', 'e', 3, 'o', 'n', 'e', 0, 0, 1, 0, 1)
	if err := c.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		return err
	}
	if _, err := c.Write(q); err != nil {
		return err
	}
	buf := make([]byte, 512)
	n, err := c.Read(buf)
	if err != nil {
		return err
	}
	if n < 12 || binary.BigEndian.Uint16(buf) != binary.BigEndian.Uint16(id[:]) || buf[2]&0x80 == 0 {
		return errors.New("not a DNS answer")
	}
	return nil
}
