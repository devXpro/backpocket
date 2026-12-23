// Package tunnel brings the WireGuard interface and the policy routing for
// LAN clients up and down.
//
// Only traffic that enters from the LAN bridge is steered: rule PrefLAN sends
// it to a routing table whose only route is "default dev wg0"; rule PrefKill
// right below it makes everything else from the LAN unreachable. When wg0 is
// missing its route disappears with it, so LAN traffic falls through to the
// kill switch instead of the cellular default route. The router's own traffic
// (including the WireGuard UDP packets themselves) keeps using the main table.
//
// IPv6 never goes through the tunnel (the Deco serves IPv4 only), so the kill
// switch has an IPv6 twin at the same preference that makes forwarded LAN
// IPv6 unreachable. Being a routing rule, it cannot be pushed aside when the
// stock firewall rebuilds FORWARD on WAN events, as the HOMENET6_FWD jump can.
//
// A rule is Backpocket's only when its selector says so, never by its
// preference alone: the firmware's scripts add rules without a preference,
// and the kernel gives such a rule the one just below the first rule after
// "local", which is PrefLAN while only the kill switch is there. Rules are
// deleted with their full selector for the same reason.
package tunnel

import (
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"

	"github.com/devXpro/backpocket/internal/firewall"
	"github.com/devXpro/backpocket/internal/wgconf"
)

// Config holds the device-side settings; Default returns the U60 Pro values.
type Config struct {
	Iface     string        // WireGuard interface
	LAN       string        // LAN bridge whose clients go through the tunnel
	Table     int           // routing table used for LAN traffic
	PrefLAN   int           // ip rule: LAN -> Table
	PrefKill  int           // ip rule: LAN -> unreachable (kill switch)
	MTU       int           // tunnel MTU unless the profile asks for less
	Keepalive time.Duration // used when the profile sets none (cellular NAT)
}

// Default returns the settings for the ZTE U60 Pro.
func Default() Config {
	return Config{Iface: "wg0", LAN: "br-lan", Table: 100, PrefLAN: 90, PrefKill: 91, MTU: 1380, Keepalive: 25 * time.Second}
}

// ownRule is one of Backpocket's ip rules: its selector and its preference.
type ownRule struct {
	selector []string
	pref     int
}

func steering(cfg Config) ownRule {
	return ownRule{[]string{"iif", cfg.LAN, "lookup", strconv.Itoa(cfg.Table)}, cfg.PrefLAN}
}

func killSwitch(cfg Config) ownRule {
	return ownRule{[]string{"iif", cfg.LAN, "unreachable"}, cfg.PrefKill}
}

// args is the "ip" command line that adds or deletes the rule (op "add" or
// "del"; family "-6" for its IPv6 twin), with the full selector.
func (o ownRule) args(op string, family ...string) []string {
	a := append(append([]string{}, family...), "rule", op)
	return append(append(a, o.selector...), "pref", strconv.Itoa(o.pref))
}

// in reports whether a listing of listRules holds the rule: "from all
// <selector>" at its preference, maybe followed by words the kernel adds
// (such as "[detached]"). Other rules at that preference do not count.
func (o ownRule) in(rules map[int][]string) bool {
	want := "from all " + strings.Join(o.selector, " ")
	for _, r := range rules[o.pref] {
		if r == want || strings.HasPrefix(r, want+" ") {
			return true
		}
	}
	return false
}

// Device configures and reads the kernel WireGuard device (*wgctrl.Client).
type Device interface {
	ConfigureDevice(name string, cfg wgtypes.Config) error
	Device(name string) (*wgtypes.Device, error)
}

// Resolver turns "host:port" into an IPv4 UDP address.
type Resolver func(endpoint string) (*net.UDPAddr, error)

// ResolveUDP4 is the production Resolver.
func ResolveUDP4(endpoint string) (*net.UDPAddr, error) { return net.ResolveUDPAddr("udp4", endpoint) }

// FirewallConfig maps a tunnel config and profile to the firewall plan input.
func FirewallConfig(cfg Config, p *wgconf.Profile) firewall.Config {
	return firewall.Config{LAN: cfg.LAN, WG: cfg.Iface, DNS: p.DNS}
}

// Up brings the tunnel up in an order that never leaks: firewall first, then
// the link and its route, then the kill switch, and only then the rule that
// sends LAN traffic into the tunnel. Calling it again repairs what is missing.
// On a running wg0 it reconfigures keys, peer, address and MTU in place, and
// the firewall follows the profile (stale DNS rules are removed).
func Up(r firewall.Runner, dev Device, resolve Resolver, cfg Config, p *wgconf.Profile) error {
	endpoint, err := resolve(p.Endpoint)
	if err != nil {
		return fmt.Errorf("resolve endpoint: %w", err)
	}
	if _, err := firewall.Sync(r, FirewallConfig(cfg, p)); err != nil {
		return fmt.Errorf("firewall: %w", err)
	}
	if _, err := r.Run("ip", "link", "show", "dev", cfg.Iface); err != nil {
		if out, err := r.Run("ip", "link", "add", "dev", cfg.Iface, "type", "wireguard"); err != nil {
			return fmt.Errorf("create %s: %w: %s", cfg.Iface, err, out)
		}
	}
	if err := dev.ConfigureDevice(cfg.Iface, wgConfig(cfg, p, endpoint)); err != nil {
		return fmt.Errorf("configure %s: %w", cfg.Iface, err)
	}
	if out, err := r.Run("ip", "address", "replace", p.Address.String(), "dev", cfg.Iface); err != nil {
		return fmt.Errorf("address %s: %w: %s", p.Address, err, out)
	}
	// Another profile's address goes only now that the new one is in place:
	// removing the last address of wg0 would take the table route with it.
	if err := pruneAddresses(r, cfg, p.Address); err != nil {
		return err
	}
	steps := [][]string{
		{"ip", "link", "set", "dev", cfg.Iface, "mtu", strconv.Itoa(mtu(cfg, p)), "up"},
		// Replies from the internet arrive on wg0 but the main table routes
		// their sources via the cellular side: strict reverse-path filtering
		// would drop them, loose mode (2) accepts them.
		{"sysctl", "-w", "net.ipv4.conf." + cfg.Iface + ".rp_filter=2"},
		{"ip", "route", "replace", "default", "dev", cfg.Iface, "table", strconv.Itoa(cfg.Table)},
	}
	for _, s := range steps {
		if out, err := r.Run(s[0], s[1:]...); err != nil {
			return fmt.Errorf("%s: %w: %s", strings.Join(s, " "), err, out)
		}
	}
	return ensureRules(r, cfg)
}

// Switch points LAN traffic at profile p, or blocks it when that fails; it
// never lets LAN traffic leave any other way. Hold comes first: the kill
// switch is armed before anything else and stays, and nothing passes while
// wg0 changes. Up then reconfigures wg0 in place (keys, peer, address, MTU),
// moves the firewall to p (the DNS redirect follows p) and restores the
// steering rule last. If Up fails, LAN traffic stays held. Callers flush the
// LAN connections afterwards, whatever the result.
func Switch(r firewall.Runner, dev Device, resolve Resolver, cfg Config, p *wgconf.Profile) error {
	if err := Hold(r, cfg); err != nil {
		return err
	}
	return Up(r, dev, resolve, cfg, p)
}

// Hold blocks LAN traffic until the next successful Up: it arms the kill
// switch, installs the guard chains (LAN IPv6 forwarding, which the IPv4 rule
// does not cover, and LAN DNS to the router) and removes the steering rule.
// The router's own addresses stay reachable from the LAN, because the local
// table is consulted before both rules.
func Hold(r firewall.Runner, cfg Config) error {
	rules, err := listRules(r)
	if err != nil {
		return err
	}
	if err := armKill(r, cfg, rules); err != nil {
		return err
	}
	if _, err := firewall.Ensure(r, firewall.Guard(cfg.LAN)); err != nil {
		return fmt.Errorf("firewall: %w", err)
	}
	steer := steering(cfg)
	if !steer.in(rules) {
		return nil
	}
	for i := 0; i < 8; i++ {
		if _, err := r.Run("ip", steer.args("del")...); err != nil {
			break
		}
	}
	if rules, err = listRules(r); err != nil {
		return err
	}
	if steer.in(rules) {
		return fmt.Errorf("LAN rule %d cannot be removed", cfg.PrefLAN)
	}
	return nil
}

// ArmKillSwitch adds the kill switch rules (IPv4 and IPv6) that are missing.
func ArmKillSwitch(r firewall.Runner, cfg Config) error {
	rules, err := listRules(r)
	if err != nil {
		return err
	}
	return armKill(r, cfg, rules)
}

// Repair re-applies the cheap, idempotent parts of Up (firewall, route,
// rules) without touching the WireGuard peer, so the handshake survives. It
// arms the kill switch first and falls back to a full Switch when the link is
// gone or holds another profile (Hold then keeps the guard chains on top
// while the endpoint does not resolve), and re-resolves the endpoint once the
// handshake is older than stale (the home IP may have changed).
func Repair(r firewall.Runner, dev Device, resolve Resolver, cfg Config, p *wgconf.Profile, now time.Time, stale time.Duration) error {
	if err := ArmKillSwitch(r, cfg); err != nil {
		return err
	}
	d, err := dev.Device(cfg.Iface)
	if err != nil || len(d.Peers) == 0 {
		return Switch(r, dev, resolve, cfg, p)
	}
	same, err := runs(r, d, cfg, p)
	if err != nil {
		return err
	}
	if !same {
		// A switch that failed half way, or a manual "backpocket up" with another
		// profile: rebuild with LAN traffic held, never steer into it.
		return Switch(r, dev, resolve, cfg, p)
	}
	if _, err := firewall.Sync(r, FirewallConfig(cfg, p)); err != nil {
		return fmt.Errorf("firewall: %w", err)
	}
	if out, err := r.Run("ip", "route", "replace", "default", "dev", cfg.Iface, "table", strconv.Itoa(cfg.Table)); err != nil {
		return fmt.Errorf("route: %w: %s", err, out)
	}
	if err := ensureRules(r, cfg); err != nil {
		return err
	}
	peer := d.Peers[0]
	if now.Sub(peer.LastHandshakeTime) < stale {
		return nil
	}
	endpoint, err := resolve(p.Endpoint)
	if err != nil {
		return fmt.Errorf("re-resolve endpoint: %w", err)
	}
	if peer.Endpoint != nil && peer.Endpoint.String() == endpoint.String() {
		return nil
	}
	update := wgtypes.PeerConfig{PublicKey: p.PeerPublicKey, UpdateOnly: true, Endpoint: endpoint}
	return dev.ConfigureDevice(cfg.Iface, wgtypes.Config{Peers: []wgtypes.PeerConfig{update}})
}

// runs reports whether wg0 holds profile p: its key pair, its one peer with
// the same preshared key, and p's address alone.
func runs(r firewall.Runner, d *wgtypes.Device, cfg Config, p *wgconf.Profile) (bool, error) {
	var psk wgtypes.Key
	if p.PresharedKey != nil {
		psk = *p.PresharedKey
	}
	if d.PublicKey != p.PrivateKey.PublicKey() || len(d.Peers) != 1 ||
		d.Peers[0].PublicKey != p.PeerPublicKey || d.Peers[0].PresharedKey != psk {
		return false, nil
	}
	addrs, err := ifaceAddrs(r, cfg.Iface)
	if err != nil {
		return false, err
	}
	return len(addrs) == 1 && addrs[0] == p.Address, nil
}

// pruneAddresses removes every IPv4 address of wg0 except keep, such as the
// address of the previous profile after a switch.
func pruneAddresses(r firewall.Runner, cfg Config, keep netip.Prefix) error {
	addrs, err := ifaceAddrs(r, cfg.Iface)
	if err != nil {
		return err
	}
	for _, a := range addrs {
		if a == keep {
			continue
		}
		if out, err := r.Run("ip", "address", "del", a.String(), "dev", cfg.Iface); err != nil {
			return fmt.Errorf("remove old address %s: %w: %s", a, err, out)
		}
	}
	return nil
}

// ifaceAddrs lists the IPv4 addresses of an interface as configured
// (host bits kept, e.g. 10.5.5.7/24).
func ifaceAddrs(r firewall.Runner, iface string) ([]netip.Prefix, error) {
	out, err := r.Run("ip", "-o", "-4", "addr", "show", "dev", iface)
	if err != nil {
		return nil, fmt.Errorf("list %s addresses: %w: %s", iface, err, out)
	}
	var addrs []netip.Prefix
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		for i := 0; i+1 < len(fields); i++ {
			if fields[i] != "inet" {
				continue
			}
			if p, err := netip.ParsePrefix(fields[i+1]); err == nil {
				addrs = append(addrs, p)
			}
		}
	}
	return addrs, nil
}

func ensureRules(r firewall.Runner, cfg Config) error {
	rules, err := listRules(r)
	if err != nil {
		return err
	}
	// Kill switch before the steering rule: a gap in between blocks, never leaks.
	if err := armKill(r, cfg, rules); err != nil {
		return err
	}
	if steer := steering(cfg); !steer.in(rules) {
		if out, err := r.Run("ip", steer.args("add")...); err != nil {
			return fmt.Errorf("LAN rule: %w: %s", err, out)
		}
	}
	return nil
}

// armKill adds the missing kill switch rules, IPv4 first (rules is the IPv4
// listing), then its IPv6 twin. deploy/start.sh adds the same two rules at
// boot when the tunnel was left on; these checks adopt them.
func armKill(r firewall.Runner, cfg Config, rules map[int][]string) error {
	kill := killSwitch(cfg)
	if !kill.in(rules) {
		if out, err := r.Run("ip", kill.args("add")...); err != nil {
			return fmt.Errorf("kill switch rule: %w: %s", err, out)
		}
	}
	rules6, err := listRules(r, "-6")
	if err != nil {
		return err
	}
	if !kill.in(rules6) {
		if out, err := r.Run("ip", kill.args("add", "-6")...); err != nil {
			return fmt.Errorf("IPv6 kill switch rule: %w: %s", err, out)
		}
	}
	return nil
}

// listRules returns "ip rule show" (or "ip -6 rule show") keyed by
// preference: the rules at each one, as "from all ...".
func listRules(r firewall.Runner, family ...string) (map[int][]string, error) {
	out, err := r.Run("ip", append(family, "rule", "show")...)
	if err != nil {
		return nil, fmt.Errorf("ip %s rule show: %w", strings.Join(family, " "), err)
	}
	rules := map[int][]string{}
	for _, line := range strings.Split(out, "\n") {
		pref, rest, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok {
			continue
		}
		if n, err := strconv.Atoi(pref); err == nil {
			rules[n] = append(rules[n], strings.TrimSpace(rest))
		}
	}
	return rules, nil
}

// HasRules reports whether the steering rule or the IPv4 kill switch is there.
func HasRules(r firewall.Runner, cfg Config) bool {
	rules, err := listRules(r)
	return err == nil && (steering(cfg).in(rules) || killSwitch(cfg).in(rules))
}

// Down removes everything Up created. The steering rule goes first, so LAN
// traffic hits the kill switch, and only then the kill switch itself. Each
// goes with its selector: a rule of the firmware's at the same preference
// stays.
func Down(r firewall.Runner, cfg Config) {
	steer, kill := steering(cfg), killSwitch(cfg)
	for _, del := range [][]string{steer.args("del"), kill.args("del"), kill.args("del", "-6")} {
		for i := 0; i < 8; i++ {
			if _, err := r.Run("ip", del...); err != nil {
				break
			}
		}
	}
	_, _ = r.Run("ip", "route", "flush", "table", strconv.Itoa(cfg.Table))
	firewall.Teardown(r, firewall.AllChains(cfg.LAN, cfg.Iface))
	_, _ = r.Run("ip", "link", "del", "dev", cfg.Iface)
}

// FlushLAN deletes the connection-tracking entries of LAN clients (IPv4 and
// the global IPv6 prefix of the LAN bridge). Qualcomm IPA offloads established
// forwarded flows in hardware; without this, connections opened before a
// switch keep their old path (e.g. the cellular IP after switching on) until
// they close. Deleting the entries makes ipacm drop the offload, and clients
// reconnect through the new path. "Nothing to delete" is not an error.
func FlushLAN(r firewall.Runner, lan string) []string {
	var flushed []string
	for _, fam := range []struct{ ipFlag, ctFamily string }{{"-4", "ipv4"}, {"-6", "ipv6"}} {
		out, err := r.Run("ip", "-o", fam.ipFlag, "addr", "show", "dev", lan, "scope", "global")
		if err != nil {
			continue
		}
		for _, prefix := range lanPrefixes(out) {
			_, _ = r.Run("conntrack", "-D", "-f", fam.ctFamily, "-s", prefix)
			flushed = append(flushed, prefix)
		}
	}
	return flushed
}

// lanPrefixes extracts the networks from "ip -o addr show" output.
func lanPrefixes(out string) []string {
	var nets []string
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		for i := 0; i+1 < len(fields); i++ {
			if fields[i] != "inet" && fields[i] != "inet6" {
				continue
			}
			if p, err := netip.ParsePrefix(fields[i+1]); err == nil {
				nets = append(nets, p.Masked().String())
			}
		}
	}
	return nets
}

// Status is what Backpocket reports about the tunnel.
type Status struct {
	Link           bool   `json:"link"`
	KillSwitch     bool   `json:"kill_switch"`      // the IPv4 rule
	KillSwitchIPv6 bool   `json:"kill_switch_ipv6"` // its IPv6 twin
	Steering       bool   `json:"steering"`
	Endpoint       string `json:"endpoint,omitempty"`
	LastHandshake  string `json:"last_handshake,omitempty"`
	HandshakeAgeS  int64  `json:"handshake_age_s,omitempty"`
	RxBytes        int64  `json:"rx_bytes"`
	TxBytes        int64  `json:"tx_bytes"`
}

// GetStatus reads the live state; it never changes anything.
func GetStatus(r firewall.Runner, dev Device, cfg Config, now time.Time) Status {
	var s Status
	if rules, err := listRules(r); err == nil {
		s.KillSwitch = killSwitch(cfg).in(rules)
		s.Steering = steering(cfg).in(rules)
	}
	if rules, err := listRules(r, "-6"); err == nil {
		s.KillSwitchIPv6 = killSwitch(cfg).in(rules)
	}
	d, err := dev.Device(cfg.Iface)
	if err != nil || len(d.Peers) == 0 {
		return s
	}
	s.Link = true
	peer := d.Peers[0]
	if peer.Endpoint != nil {
		s.Endpoint = peer.Endpoint.String()
	}
	if !peer.LastHandshakeTime.IsZero() {
		s.LastHandshake = peer.LastHandshakeTime.UTC().Format(time.RFC3339)
		s.HandshakeAgeS = int64(now.Sub(peer.LastHandshakeTime) / time.Second)
	}
	s.RxBytes, s.TxBytes = peer.ReceiveBytes, peer.TransmitBytes
	return s
}

func mtu(cfg Config, p *wgconf.Profile) int {
	if p.MTU != 0 && p.MTU < cfg.MTU {
		return p.MTU
	}
	return cfg.MTU
}

// wgConfig always allows 0.0.0.0/0 on the peer, whatever the profile says:
// WireGuard routes by AllowedIPs, and a full tunnel needs all of IPv4.
func wgConfig(cfg Config, p *wgconf.Profile, endpoint *net.UDPAddr) wgtypes.Config {
	keepalive := p.Keepalive
	if keepalive == 0 {
		keepalive = cfg.Keepalive
	}
	priv := p.PrivateKey
	return wgtypes.Config{
		PrivateKey:   &priv,
		ReplacePeers: true,
		Peers: []wgtypes.PeerConfig{{
			PublicKey:                   p.PeerPublicKey,
			PresharedKey:                p.PresharedKey,
			Endpoint:                    endpoint,
			PersistentKeepaliveInterval: &keepalive,
			ReplaceAllowedIPs:           true,
			AllowedIPs:                  []net.IPNet{{IP: net.IPv4zero.To4(), Mask: net.CIDRMask(0, 32)}},
		}},
	}
}
