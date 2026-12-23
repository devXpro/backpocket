// Package firewall owns Backpocket's netfilter rules.
//
// Every rule lives in a chain named HOMENET_*; the stock chains only get one
// jump each, kept at position 1. The prefix is the VPN part's old name, kept
// on purpose: these chains are kernel state that a running install already
// owns, and renaming them would strand its rules on the router. The stock firewall (fw3/QCMAP) may rebuild
// its chains at any time, so Ensure is idempotent and meant to be called
// periodically. Teardown removes the jumps and the chains and nothing else.
package firewall

import (
	"fmt"
	"net/netip"
	"strings"
)

// Runner executes one command and returns its combined output.
type Runner interface {
	Run(name string, args ...string) (string, error)
}

// Config describes what the tunnel needs from netfilter.
type Config struct {
	LAN string     // LAN bridge, e.g. "br-lan"
	WG  string     // tunnel interface, e.g. "wg0"
	DNS netip.Addr // DNS server reached through the tunnel; invalid = no DNS redirect
}

// Chain is one chain Backpocket owns, hooked into a stock chain.
type Chain struct {
	Cmd    string // "iptables" or "ip6tables"
	Table  string
	Parent string // stock chain that jumps to Name
	Name   string
	Rules  [][]string
}

// Plan returns the chains for cfg. It is pure, so it can be tested and shown
// (backpocket plan) without touching the system.
func Plan(cfg Config) []Chain {
	lan, wg := cfg.LAN, cfg.WG
	chains := []Chain{
		{Cmd: "iptables", Table: "filter", Parent: "FORWARD", Name: "HOMENET_FWD", Rules: [][]string{
			{"-i", lan, "-o", wg, "-j", "ACCEPT"},
			{"-i", wg, "-o", lan, "-m", "conntrack", "--ctstate", "RELATED,ESTABLISHED", "-j", "ACCEPT"},
		}},
		{Cmd: "iptables", Table: "nat", Parent: "POSTROUTING", Name: "HOMENET_POST", Rules: [][]string{
			{"-o", wg, "-j", "MASQUERADE"},
		}},
		{Cmd: "iptables", Table: "mangle", Parent: "FORWARD", Name: "HOMENET_MSS", Rules: [][]string{
			{"-o", wg, "-p", "tcp", "--tcp-flags", "SYN,RST", "SYN", "-j", "TCPMSS", "--clamp-mss-to-pmtu"},
		}},
		ipv6Forward(lan),
		ipv6DNS(lan),
	}
	if cfg.DNS.IsValid() {
		dst := cfg.DNS.String()
		chains = append(chains,
			Chain{Cmd: "iptables", Table: "nat", Parent: "PREROUTING", Name: "HOMENET_PRE", Rules: [][]string{
				{"-i", lan, "-p", "udp", "--dport", "53", "-j", "DNAT", "--to-destination", dst},
				{"-i", lan, "-p", "tcp", "--dport", "53", "-j", "DNAT", "--to-destination", dst},
			}},
			dnsGuard(lan),
		)
	}
	return chains
}

// Guard returns the chains that block what the IPv4 kill switch rule does not:
// LAN IPv6 forwarding and LAN DNS queries to the router itself (dnsmasq
// resolves through the cellular side). They are the same chains Plan returns,
// so Ensure and Sync never fight over them.
func Guard(lan string) []Chain {
	return []Chain{ipv6Forward(lan), ipv6DNS(lan), dnsGuard(lan)}
}

// The Deco serves IPv4 only, so LAN IPv6 must not leave through the cellular
// side while the tunnel is on.
func ipv6Forward(lan string) Chain {
	return Chain{Cmd: "ip6tables", Table: "filter", Parent: "FORWARD", Name: "HOMENET6_FWD", Rules: [][]string{
		{"-i", lan, "-j", "REJECT", "--reject-with", "icmp6-adm-prohibited"},
	}}
}

func ipv6DNS(lan string) Chain {
	return Chain{Cmd: "ip6tables", Table: "filter", Parent: "INPUT", Name: "HOMENET6_IN", Rules: dnsReject(lan)}
}

// dnsGuard is the safety net under the DNS redirect: if the DNAT is gone, LAN
// DNS must fail instead of reaching dnsmasq, which resolves through the
// cellular side.
func dnsGuard(lan string) Chain {
	return Chain{Cmd: "iptables", Table: "filter", Parent: "INPUT", Name: "HOMENET_IN", Rules: dnsReject(lan)}
}

func dnsReject(lan string) [][]string {
	return [][]string{
		{"-i", lan, "-p", "udp", "--dport", "53", "-j", "REJECT"},
		{"-i", lan, "-p", "tcp", "--dport", "53", "-j", "REJECT", "--reject-with", "tcp-reset"},
	}
}

// Ensure makes every chain hold exactly its planned rules and keeps every jump
// at position 1. Stale rules (the DNS target of a previous profile, say) are
// deleted only after the planned rules are in place, so a chain never lacks a
// planned rule while it changes. It returns the number of changes made, so
// callers can log repairs.
func Ensure(r Runner, chains []Chain) (int, error) {
	changes := 0
	for _, c := range chains {
		n, err := syncRules(r, c)
		changes += n
		if err != nil {
			return changes, err
		}
		n, err = ensureJumpFirst(r, c)
		changes += n
		if err != nil {
			return changes, err
		}
	}
	return changes, nil
}

// syncRules makes c.Name hold exactly c.Rules. When the chain differs in any
// way it appends the whole plan, then deletes the old rules from the top.
// Comparing "iptables -S" text with the plan is unreliable (iptables adds
// implicit matches such as "-m udp"), so it checks with -C and counts rules.
func syncRules(r Runner, c Chain) (int, error) {
	out, err := ipt(r, c, "-S", c.Name)
	if err != nil {
		if _, err := ipt(r, c, "-N", c.Name); err != nil {
			return 0, fmt.Errorf("%s create %s: %w", c.Cmd, c.Name, err)
		}
		n, err := appendRules(r, c)
		return 1 + n, err
	}
	old := countRules(out, c.Name)
	if old == len(c.Rules) && allPresent(r, c) {
		return 0, nil
	}
	n, err := appendRules(r, c)
	if err != nil {
		return n, err
	}
	for i := 0; i < old; i++ {
		if _, err := ipt(r, c, "-D", c.Name, "1"); err != nil {
			return n + i, fmt.Errorf("%s %s delete stale rule: %w", c.Cmd, c.Name, err)
		}
	}
	return n + old, nil
}

func appendRules(r Runner, c Chain) (int, error) {
	for i, rule := range c.Rules {
		if _, err := ipt(r, c, append([]string{"-A", c.Name}, rule...)...); err != nil {
			return i, fmt.Errorf("%s %s add %v: %w", c.Cmd, c.Name, rule, err)
		}
	}
	return len(c.Rules), nil
}

func allPresent(r Runner, c Chain) bool {
	for _, rule := range c.Rules {
		if _, err := ipt(r, c, append([]string{"-C", c.Name}, rule...)...); err != nil {
			return false
		}
	}
	return true
}

// countRules counts the rules in an "iptables -S chain" listing.
func countRules(listing, chain string) int {
	n := 0
	for _, line := range strings.Split(listing, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "-A "+chain+" ") {
			n++
		}
	}
	return n
}

// ensureJumpFirst makes the parent's first rule the jump into c.Name.
func ensureJumpFirst(r Runner, c Chain) (int, error) {
	out, err := ipt(r, c, "-S", c.Parent)
	if err != nil {
		return 0, fmt.Errorf("%s list %s: %w", c.Cmd, c.Parent, err)
	}
	want := fmt.Sprintf("-A %s -j %s", c.Parent, c.Name)
	if first := firstRule(out, c.Parent); first == want {
		return 0, nil
	}
	removeJumps(r, c)
	if _, err := ipt(r, c, "-I", c.Parent, "1", "-j", c.Name); err != nil {
		return 1, fmt.Errorf("%s hook %s into %s: %w", c.Cmd, c.Name, c.Parent, err)
	}
	return 1, nil
}

func firstRule(listing, parent string) string {
	prefix := "-A " + parent + " "
	for _, line := range strings.Split(listing, "\n") {
		if line = strings.TrimSpace(line); strings.HasPrefix(line, prefix) {
			return line
		}
	}
	return ""
}

// removeJumps deletes every jump from the parent into c.Name (there should be
// at most one, but a crash between insert and check could leave two).
func removeJumps(r Runner, c Chain) {
	for i := 0; i < 8; i++ {
		if _, err := ipt(r, c, "-D", c.Parent, "-j", c.Name); err != nil {
			return
		}
	}
}

// Teardown removes the jumps and chains. Missing pieces are not an error.
func Teardown(r Runner, chains []Chain) {
	for _, c := range chains {
		removeJumps(r, c)
		_, _ = ipt(r, c, "-F", c.Name)
		_, _ = ipt(r, c, "-X", c.Name)
	}
}

// Sync makes netfilter match Plan(cfg): Ensure for the planned chains, then
// Teardown for every chain Backpocket may own that the plan lacks, such as the
// DNS redirect and its guard left by a previous profile when the new one has
// no DNS server. Teardown is best effort; the next repair retries.
func Sync(r Runner, cfg Config) (int, error) {
	plan := Plan(cfg)
	changes, err := Ensure(r, plan)
	if err != nil {
		return changes, err
	}
	planned := map[string]bool{}
	for _, c := range plan {
		planned[c.Cmd+"/"+c.Table+"/"+c.Name] = true
	}
	for _, c := range AllChains(cfg.LAN, cfg.WG) {
		if planned[c.Cmd+"/"+c.Table+"/"+c.Name] {
			continue
		}
		if _, err := ipt(r, c, "-S", c.Name); err != nil {
			continue // absent
		}
		Teardown(r, []Chain{c})
		changes++
	}
	return changes, nil
}

// AllChains lists every chain Backpocket may own, so Teardown also cleans up
// chains from a previous run whose profile had a DNS server.
func AllChains(lan, wg string) []Chain {
	return Plan(Config{LAN: lan, WG: wg, DNS: netip.MustParseAddr("127.0.0.1")})
}

func ipt(r Runner, c Chain, args ...string) (string, error) {
	return r.Run(c.Cmd, append([]string{"-w", "2", "-t", c.Table}, args...)...)
}
