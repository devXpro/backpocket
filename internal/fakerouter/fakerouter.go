// Package fakerouter is an in-memory router for tests: it answers the
// commands Backpocket runs (ip rule/route/link/address, iptables, ip6tables,
// conntrack, sysctl; for the teardown also tc qdisc show/del, uci get and the
// firmware's accelerator switch) and the WireGuard device calls, and keeps
// enough state to check invariants after every single step.
//
// It models two kernel behaviours that matter for leak checks: deleting wg0
// takes its addresses, configuration and table route with it, and deleting
// the last IPv4 address of wg0 removes the route through it.
package fakerouter

import (
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
)

// Router is the fake. The zero value is not usable; call New.
type Router struct {
	Rules     map[int][]string    // ip rule preference -> rules, e.g. "iif br-lan unreachable"
	Rules6    map[int][]string    // the same for "ip -6 rule"
	Chains    map[string][]string // "cmd/table/chain" -> rules as "-A chain spec"
	Link      bool                // wg0 exists
	Up        bool                // wg0 is up
	Addrs     []string            // IPv4 addresses of wg0
	Route     bool                // "default dev wg0" in the LAN table
	MTU       int
	Dev       wgtypes.Device // wg0 configuration (keys, peers)
	Handshake time.Time      // reported for every peer
	Calls     []string       // every command and device change, in order

	// Qdiscs per device as "kind handle parent" ("mq 0: root", "htb 1: root",
	// "ingress ffff: ffff:fff1"); tc never lists a built-in noop root, so an
	// unused ifb has none. UCI holds the values "uci -q get" reads; the
	// firmware's accelerator switch sets zwrt_router.tmp_router.close_ipa_acce.
	Qdiscs map[string][]string `json:",omitempty"`
	UCI    map[string]string   `json:",omitempty"`

	// After runs after every command and device change (also failed ones),
	// with the call as recorded in Calls.
	After func(call string) `json:"-"`
	// Fail, when set, may fail a call before it changes anything.
	Fail func(call string) error `json:"-"`
}

// New returns a router with the stock chains and rules of the U60 Pro.
func New() *Router {
	r := &Router{
		Rules:  map[int][]string{0: {"lookup local"}, 32766: {"lookup main"}, 32767: {"lookup default"}},
		Rules6: map[int][]string{0: {"lookup local"}, 32766: {"lookup main"}},
		Chains: map[string][]string{},
	}
	for _, cmd := range []string{"iptables", "ip6tables"} {
		for _, t := range []string{"filter/INPUT", "filter/FORWARD", "nat/PREROUTING", "nat/POSTROUTING", "mangle/FORWARD"} {
			table, chain, _ := strings.Cut(t, "/")
			r.Chains[cmd+"/"+table+"/"+chain] = []string{"-A " + chain + " -j stock_" + strings.ToLower(chain)}
		}
	}
	return r
}

// KillSwitch reports whether the LAN unreachable rule (pref 91) exists.
func (r *Router) KillSwitch() bool { return slices.Contains(r.Rules[91], "iif br-lan unreachable") }

// KillSwitch6 reports whether the IPv6 LAN unreachable rule (pref 91) exists.
func (r *Router) KillSwitch6() bool { return slices.Contains(r.Rules6[91], "iif br-lan unreachable") }

// Steering reports whether the rule sending LAN traffic to table 100 exists.
func (r *Router) Steering() bool { return slices.Contains(r.Rules[90], "iif br-lan lookup 100") }

// Hooked reports whether chain exists and the parent's first rule jumps to it.
func (r *Router) Hooked(cmd, table, parent, chain string) bool {
	if _, ok := r.Chains[cmd+"/"+table+"/"+chain]; !ok {
		return false
	}
	p := r.Chains[cmd+"/"+table+"/"+parent]
	return len(p) > 0 && p[0] == "-A "+parent+" -j "+chain
}

// DNSTargets lists the --to-destination values in HOMENET_PRE, in order.
func (r *Router) DNSTargets() []string {
	var out []string
	for _, rule := range r.Chains["iptables/nat/HOMENET_PRE"] {
		f := strings.Fields(rule)
		for i := 0; i+1 < len(f); i++ {
			if f[i] == "--to-destination" {
				out = append(out, f[i+1])
			}
		}
	}
	return out
}

// Run executes one command.
func (r *Router) Run(name string, args ...string) (string, error) {
	call := name + " " + strings.Join(args, " ")
	r.Calls = append(r.Calls, call)
	var (
		out string
		err error
	)
	if r.Fail != nil {
		err = r.Fail(call)
	}
	if err == nil {
		switch name {
		case "iptables", "ip6tables":
			out, err = r.ipt(name, args)
		case "ip":
			out, err = r.ip(args)
		case "tc":
			out, err = r.tc(args)
		case "uci":
			out, err = r.uci(args)
		case "sh":
			out, err = r.sh(args)
		case "sysctl", "conntrack":
		default:
			err = fmt.Errorf("fakerouter: unknown command %q", call)
		}
	}
	if r.After != nil {
		r.After(call)
	}
	return out, err
}

// ConfigureDevice applies a WireGuard configuration to wg0.
func (r *Router) ConfigureDevice(name string, c wgtypes.Config) error {
	call := "wg set " + name
	r.Calls = append(r.Calls, call)
	err := r.configure(name, c)
	if r.After != nil {
		r.After(call)
	}
	return err
}

func (r *Router) configure(name string, c wgtypes.Config) error {
	if r.Fail != nil {
		if err := r.Fail("wg set " + name); err != nil {
			return err
		}
	}
	if name != "wg0" || !r.Link {
		return errors.New("no such device")
	}
	if c.PrivateKey != nil {
		r.Dev.PrivateKey, r.Dev.PublicKey = *c.PrivateKey, c.PrivateKey.PublicKey()
	}
	if c.ReplacePeers {
		r.Dev.Peers = nil
	}
	for _, pc := range c.Peers {
		i := slices.IndexFunc(r.Dev.Peers, func(p wgtypes.Peer) bool { return p.PublicKey == pc.PublicKey })
		if i < 0 {
			if pc.UpdateOnly {
				continue
			}
			r.Dev.Peers = append(r.Dev.Peers, wgtypes.Peer{PublicKey: pc.PublicKey})
			i = len(r.Dev.Peers) - 1
		}
		p := &r.Dev.Peers[i]
		if pc.PresharedKey != nil {
			p.PresharedKey = *pc.PresharedKey
		}
		if pc.Endpoint != nil {
			p.Endpoint = pc.Endpoint
		}
		if pc.ReplaceAllowedIPs {
			p.AllowedIPs = append([]net.IPNet(nil), pc.AllowedIPs...)
		}
	}
	return nil
}

// Device returns wg0 as the kernel would.
func (r *Router) Device(name string) (*wgtypes.Device, error) {
	if name != "wg0" || !r.Link {
		return nil, errors.New("no such device")
	}
	d := r.Dev
	d.Name = name
	d.Peers = slices.Clone(r.Dev.Peers)
	for i := range d.Peers {
		d.Peers[i].LastHandshakeTime = r.Handshake
	}
	return &d, nil
}

// rule handles "rule show", "rule add SELECTOR... [pref N]" and "rule del
// [SELECTOR...] pref N" on one address family's rules, as the kernel does: a
// rule added without a preference gets the one just below the first rule
// after "local" (the firmware's scripts add rules so), and a delete takes the
// first rule at the preference that has the selector, or any rule there when
// none is given.
func rule(rules map[int][]string, a []string) (string, error) {
	line := strings.Join(a, " ")
	switch {
	case line == "rule show":
		var prefs []int
		for p := range rules {
			prefs = append(prefs, p)
		}
		slices.Sort(prefs)
		var b strings.Builder
		for _, p := range prefs {
			for _, rule := range rules[p] {
				fmt.Fprintf(&b, "%d:\tfrom all %s\n", p, rule)
			}
		}
		return strings.TrimSpace(b.String()), nil
	case len(a) > 2 && a[0] == "rule" && a[1] == "add":
		r, pref, ok := withPref(a[2:])
		if !ok {
			var prefs []int
			for p := range rules {
				prefs = append(prefs, p)
			}
			slices.Sort(prefs)
			if len(prefs) > 1 && prefs[1] > 0 {
				pref = prefs[1] - 1
			}
		}
		if r == "" {
			return "", errors.New("bad rule")
		}
		if slices.Contains(rules[pref], r) {
			return "", errors.New("RTNETLINK answers: File exists")
		}
		rules[pref] = append(rules[pref], r)
	case len(a) > 2 && a[0] == "rule" && a[1] == "del":
		r, pref, ok := withPref(a[2:])
		if !ok {
			return "", fmt.Errorf("fakerouter: rule del without a preference %q", line)
		}
		i := slices.IndexFunc(rules[pref], func(have string) bool { return r == "" || have == r })
		if i < 0 {
			return "", errors.New("RTNETLINK answers: No such file or directory")
		}
		if rules[pref] = slices.Delete(slices.Clone(rules[pref]), i, i+1); len(rules[pref]) == 0 {
			delete(rules, pref)
		}
	default:
		return "", fmt.Errorf("fakerouter: unknown rule command %q", line)
	}
	return "", nil
}

func (r *Router) ip(a []string) (string, error) {
	line := strings.Join(a, " ")
	switch {
	case len(a) > 0 && a[0] == "rule":
		return rule(r.Rules, a)
	case len(a) > 1 && a[0] == "-6" && a[1] == "rule":
		return rule(r.Rules6, a[1:])
	case line == "link show dev wg0":
		if !r.Link {
			return "", errors.New(`device "wg0" does not exist`)
		}
	case line == "link add dev wg0 type wireguard":
		if r.Link {
			return "", errors.New("RTNETLINK answers: File exists")
		}
		r.Link = true
	case line == "link del dev wg0":
		if !r.Link {
			return "", errors.New("cannot find device")
		}
		r.Link, r.Up, r.Addrs, r.Route, r.MTU, r.Dev = false, false, nil, false, 0, wgtypes.Device{}
	case strings.HasPrefix(line, "link set dev wg0 mtu "):
		if !r.Link {
			return "", errors.New("cannot find device")
		}
		r.MTU, _ = strconv.Atoi(a[5])
		r.Up = slices.Contains(a, "up")
	case strings.HasPrefix(line, "address replace ") && strings.HasSuffix(line, " dev wg0"):
		if !r.Link {
			return "", errors.New("cannot find device")
		}
		if !slices.Contains(r.Addrs, a[2]) {
			r.Addrs = append(r.Addrs, a[2])
		}
	case strings.HasPrefix(line, "address del ") && strings.HasSuffix(line, " dev wg0"):
		i := slices.Index(r.Addrs, a[2])
		if i < 0 {
			return "", errors.New("RTNETLINK answers: Cannot assign requested address")
		}
		if r.Addrs = slices.Delete(r.Addrs, i, i+1); len(r.Addrs) == 0 {
			r.Route = false // the kernel flushes routes via a device without IPv4 addresses
		}
	case line == "-o -4 addr show dev wg0":
		if !r.Link {
			return "", errors.New(`device "wg0" does not exist`)
		}
		var b strings.Builder
		for _, addr := range r.Addrs {
			fmt.Fprintf(&b, "7: wg0    inet %s scope global wg0\\       valid_lft forever preferred_lft forever\n", addr)
		}
		return strings.TrimSpace(b.String()), nil
	case line == "-o -4 addr show dev br-lan scope global":
		return "6: br-lan    inet 192.168.0.1/24 brd 192.168.0.255 scope global br-lan\\       valid_lft forever preferred_lft forever", nil
	case line == "-o -6 addr show dev br-lan scope global":
		return "6: br-lan    inet6 2001:db8:7069:86ba::1/64 scope global dynamic \\       valid_lft 7000sec preferred_lft 3000sec", nil
	case line == "route replace default dev wg0 table 100":
		if !r.Link || !r.Up {
			return "", errors.New("RTNETLINK answers: Network is down")
		}
		r.Route = true
	case line == "route flush table 100":
		r.Route = false
	case strings.HasPrefix(line, "link set dev ifb") && (a[4] == "up" || a[4] == "down"):
	default:
		return "", fmt.Errorf("fakerouter: unknown ip command %q", line)
	}
	return "", nil
}

// tc handles "qdisc show" and "qdisc del dev X root|ingress".
func (r *Router) tc(a []string) (string, error) {
	line := strings.Join(a, " ")
	switch {
	case line == "qdisc show":
		devs := make([]string, 0, len(r.Qdiscs))
		for d := range r.Qdiscs {
			devs = append(devs, d)
		}
		slices.Sort(devs)
		var b strings.Builder
		for _, d := range devs {
			for _, q := range r.Qdiscs[d] {
				f := strings.Fields(q)
				where := "root"
				if f[2] != "root" {
					where = "parent " + f[2]
				}
				fmt.Fprintf(&b, "qdisc %s %s dev %s %s refcnt 2\n", f[0], f[1], d, where)
			}
		}
		return b.String(), nil
	case len(a) == 5 && a[0] == "qdisc" && a[1] == "del" && a[2] == "dev":
		dev, which := a[3], a[4]
		i := slices.IndexFunc(r.Qdiscs[dev], func(q string) bool {
			f := strings.Fields(q)
			return which == "root" && f[2] == "root" || which == "ingress" && f[0] == "ingress"
		})
		if i < 0 {
			return "", errors.New("RTNETLINK answers: No such file or directory")
		}
		r.Qdiscs[dev] = slices.Delete(r.Qdiscs[dev], i, i+1)
		if which == "root" && strings.HasPrefix(dev, "wlan") {
			r.Qdiscs[dev] = append(r.Qdiscs[dev], "mq 0: root") // the driver's default comes back
		}
		if len(r.Qdiscs[dev]) == 0 {
			delete(r.Qdiscs, dev)
		}
		return "", nil
	}
	return "", fmt.Errorf("fakerouter: unknown tc command %q", line)
}

// uci handles "-q get KEY".
func (r *Router) uci(a []string) (string, error) {
	if len(a) == 3 && a[0] == "-q" && a[1] == "get" {
		if v, ok := r.UCI[a[2]]; ok {
			return v, nil
		}
		return "", errors.New("exit status 1")
	}
	return "", fmt.Errorf("fakerouter: unknown uci command %q", strings.Join(a, " "))
}

// sh handles the firmware's accelerator switch.
func (r *Router) sh(a []string) (string, error) {
	line := strings.Join(a, " ")
	for arg, v := range map[string]string{"on": "0", "off": "1"} {
		if line == "-c . /sbin/router_common.sh; accelate_modem_proc "+arg {
			if r.UCI == nil {
				r.UCI = map[string]string{}
			}
			r.UCI["zwrt_router.tmp_router.close_ipa_acce"] = v
			return "", nil
		}
	}
	return "", fmt.Errorf("fakerouter: unknown sh command %q", line)
}

// ipt handles "-w 2 -t TABLE OP CHAIN [SPEC...]".
func (r *Router) ipt(cmd string, a []string) (string, error) {
	if len(a) < 6 || a[0] != "-w" || a[2] != "-t" {
		return "", fmt.Errorf("fakerouter: unexpected %s %v", cmd, a)
	}
	table, op, chain := a[3], a[4], a[5]
	key := cmd + "/" + table + "/" + chain
	rules, exists := r.Chains[key]
	spec := strings.Join(a[6:], " ")
	if !exists && op != "-N" {
		return "", fmt.Errorf("%s: No chain/target/match by that name", cmd)
	}
	switch op {
	case "-S":
		head := "-N " + chain
		if strings.ToUpper(chain) == chain && !strings.HasPrefix(chain, "HOMENET") {
			head = "-P " + chain + " ACCEPT"
		}
		return strings.Join(append([]string{head}, rules...), "\n"), nil
	case "-N":
		if exists {
			return "", errors.New("chain already exists")
		}
		r.Chains[key] = []string{}
	case "-C":
		if !slices.Contains(rules, "-A "+chain+" "+spec) {
			return "", errors.New("bad rule (does a matching rule exist in that chain?)")
		}
	case "-A":
		r.Chains[key] = append(rules, "-A "+chain+" "+spec)
	case "-I": // -I CHAIN 1 SPEC...
		r.Chains[key] = append([]string{"-A " + chain + " " + strings.Join(a[7:], " ")}, rules...)
	case "-D":
		i := slices.Index(rules, "-A "+chain+" "+spec)
		if n, err := strconv.Atoi(spec); err == nil {
			i = n - 1
		}
		if i < 0 || i >= len(rules) {
			return "", errors.New("bad rule (does a matching rule exist in that chain?)")
		}
		r.Chains[key] = slices.Delete(slices.Clone(rules), i, i+1)
	case "-F":
		r.Chains[key] = []string{}
	case "-X":
		for k, rs := range r.Chains {
			if strings.HasPrefix(k, cmd+"/"+table+"/") && slices.Contains(rs, "-A "+k[len(cmd+"/"+table+"/"):]+" -j "+chain) {
				return "", errors.New("too many links")
			}
		}
		delete(r.Chains, key)
	default:
		return "", fmt.Errorf("fakerouter: unknown op %s", op)
	}
	return "", nil
}

// withPref splits "SELECTOR... pref N" into the selector and N; ok is false
// when the words end without a preference.
func withPref(a []string) (selector string, pref int, ok bool) {
	if n := len(a); n >= 2 && a[n-2] == "pref" {
		if p, err := strconv.Atoi(a[n-1]); err == nil {
			return strings.Join(a[:n-2], " "), p, true
		}
	}
	return strings.Join(a, " "), 0, false
}
