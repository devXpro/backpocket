package firewall

import (
	"errors"
	"net/netip"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// fakeIPT is a tiny in-memory iptables: enough of -N/-S/-C/-A/-I/-D/-F/-X
// to check that Ensure is idempotent and keeps jumps on top.
type fakeIPT struct {
	chains map[string][]string // "cmd/table/chain" -> rules as "-A chain spec"
	calls  []string
	after  func() // runs after every command: invariant checks
}

func newFake() *fakeIPT {
	f := &fakeIPT{chains: map[string][]string{}}
	for _, cmd := range []string{"iptables", "ip6tables"} {
		for _, t := range []string{"filter/INPUT", "filter/FORWARD", "nat/PREROUTING", "nat/POSTROUTING", "mangle/FORWARD"} {
			table, chain, _ := strings.Cut(t, "/")
			f.chains[cmd+"/"+table+"/"+chain] = []string{"-A " + chain + " -j stock_rule"}
		}
	}
	return f
}

func (f *fakeIPT) Run(name string, args ...string) (string, error) {
	out, err := f.run(name, args...)
	if f.after != nil {
		f.after()
	}
	return out, err
}

func (f *fakeIPT) run(name string, args ...string) (string, error) {
	f.calls = append(f.calls, name+" "+strings.Join(args, " "))
	table, op, chain := args[3], args[4], args[5]
	key := name + "/" + table + "/" + chain
	rules, exists := f.chains[key]
	spec := strings.Join(args[6:], " ")
	if !exists && op != "-N" && op != "-X" {
		return "", errors.New("no chain")
	}
	switch op {
	case "-S":
		return "-N " + chain + "\n" + strings.Join(rules, "\n"), nil
	case "-N":
		if exists {
			return "", errors.New("chain exists")
		}
		f.chains[key] = nil
	case "-C":
		for _, r := range rules {
			if r == "-A "+chain+" "+spec {
				return "", nil
			}
		}
		return "", errors.New("missing")
	case "-A":
		f.chains[key] = append(rules, "-A "+chain+" "+spec)
	case "-I": // -I chain 1 spec...
		f.chains[key] = append([]string{"-A " + chain + " " + strings.Join(args[7:], " ")}, rules...)
	case "-D":
		if n, err := strconv.Atoi(spec); err == nil { // delete by rule number
			if n < 1 || n > len(rules) {
				return "", errors.New("index out of range")
			}
			f.chains[key] = append(rules[:n-1:n-1], rules[n:]...)
			return "", nil
		}
		for i, r := range rules {
			if r == "-A "+chain+" "+spec {
				f.chains[key] = append(rules[:i:i], rules[i+1:]...)
				return "", nil
			}
		}
		return "", errors.New("missing")
	case "-F":
		f.chains[key] = nil
	case "-X":
		delete(f.chains, key)
	}
	return "", nil
}

func cfg() Config {
	return Config{LAN: "br-lan", WG: "wg0", DNS: netip.MustParseAddr("192.168.68.1")}
}

func TestEnsureIsIdempotent(t *testing.T) {
	f := newFake()
	chains := Plan(cfg())
	n, err := Ensure(f, chains)
	if err != nil || n == 0 {
		t.Fatalf("first Ensure: n=%d err=%v", n, err)
	}
	n, err = Ensure(f, chains)
	if err != nil || n != 0 {
		t.Fatalf("second Ensure must change nothing: n=%d err=%v", n, err)
	}
	if got := f.chains["iptables/filter/FORWARD"][0]; got != "-A FORWARD -j HOMENET_FWD" {
		t.Errorf("FORWARD first rule = %q", got)
	}
}

func TestEnsureMovesJumpBackOnTop(t *testing.T) {
	f := newFake()
	chains := Plan(cfg())
	if _, err := Ensure(f, chains); err != nil {
		t.Fatal(err)
	}
	// The stock firewall inserts its own rule above ours.
	key := "iptables/filter/FORWARD"
	f.chains[key] = append([]string{"-A FORWARD -j qcmap_rule"}, f.chains[key]...)
	n, err := Ensure(f, chains)
	if err != nil || n != 1 {
		t.Fatalf("repair: n=%d err=%v", n, err)
	}
	if f.chains[key][0] != "-A FORWARD -j HOMENET_FWD" {
		t.Errorf("jump not on top: %v", f.chains[key])
	}
	jumps := 0
	for _, r := range f.chains[key] {
		if r == "-A FORWARD -j HOMENET_FWD" {
			jumps++
		}
	}
	if jumps != 1 {
		t.Errorf("want one jump, got %d", jumps)
	}
}

func TestTeardownLeavesStockRules(t *testing.T) {
	f := newFake()
	if _, err := Ensure(f, Plan(cfg())); err != nil {
		t.Fatal(err)
	}
	Teardown(f, AllChains("br-lan", "wg0"))
	for key, rules := range f.chains {
		if strings.Contains(key, "HOMENET") {
			t.Errorf("chain %s still exists", key)
		}
		for _, r := range rules {
			if strings.Contains(r, "HOMENET") {
				t.Errorf("%s still jumps: %s", key, r)
			}
		}
	}
	if f.chains["iptables/filter/FORWARD"][0] != "-A FORWARD -j stock_rule" {
		t.Error("stock rule lost")
	}
}

func TestNoDNSNoRedirect(t *testing.T) {
	for _, c := range Plan(Config{LAN: "br-lan", WG: "wg0"}) {
		if c.Name == "HOMENET_PRE" || c.Name == "HOMENET_IN" {
			t.Errorf("chain %s must not exist without a DNS server", c.Name)
		}
	}
}

func TestEnsureReplacesStaleDNSTarget(t *testing.T) {
	f := newFake()
	if _, err := Ensure(f, Plan(cfg())); err != nil { // DNS 192.168.68.1
		t.Fatal(err)
	}
	next := cfg()
	next.DNS = netip.MustParseAddr("10.5.5.1")
	pre := "iptables/nat/HOMENET_PRE"
	f.after = func() { // LAN DNS must stay redirected at every step
		udp, tcp := 0, 0
		for _, r := range f.chains[pre] {
			if strings.Contains(r, "-p udp") {
				udp++
			}
			if strings.Contains(r, "-p tcp") {
				tcp++
			}
		}
		if udp == 0 || tcp == 0 {
			t.Fatalf("HOMENET_PRE without a DNAT rule for both protocols: %v", f.chains[pre])
		}
	}
	if _, err := Ensure(f, Plan(next)); err != nil {
		t.Fatal(err)
	}
	f.after = nil
	want := []string{
		"-A HOMENET_PRE -i br-lan -p udp --dport 53 -j DNAT --to-destination 10.5.5.1",
		"-A HOMENET_PRE -i br-lan -p tcp --dport 53 -j DNAT --to-destination 10.5.5.1",
	}
	if got := f.chains[pre]; !reflect.DeepEqual(got, want) {
		t.Errorf("HOMENET_PRE = %v, want %v", got, want)
	}
	if f.chains["iptables/nat/PREROUTING"][0] != "-A PREROUTING -j HOMENET_PRE" {
		t.Errorf("PREROUTING = %v", f.chains["iptables/nat/PREROUTING"])
	}
	if n, err := Ensure(f, Plan(next)); err != nil || n != 0 {
		t.Errorf("Ensure after the switch must change nothing: n=%d err=%v", n, err)
	}
}

func TestEnsureDropsDuplicatesAndStrangers(t *testing.T) {
	f := newFake()
	chains := Plan(cfg())
	if _, err := Ensure(f, chains); err != nil {
		t.Fatal(err)
	}
	fwd := "iptables/filter/HOMENET_FWD"
	f.chains[fwd] = append(f.chains[fwd], f.chains[fwd][0], "-A HOMENET_FWD -j ACCEPT")
	if _, err := Ensure(f, chains); err != nil {
		t.Fatal(err)
	}
	if got := f.chains[fwd]; len(got) != 2 || strings.Contains(strings.Join(got, "\n"), "HOMENET_FWD -j ACCEPT") {
		t.Errorf("HOMENET_FWD = %v", got)
	}
}

func TestSyncTearsDownChainsThePlanLacks(t *testing.T) {
	f := newFake()
	if _, err := Sync(f, cfg()); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"iptables/nat/HOMENET_PRE", "iptables/filter/HOMENET_IN"} {
		if _, ok := f.chains[k]; !ok {
			t.Fatalf("%s missing with a DNS server", k)
		}
	}
	noDNS := Config{LAN: "br-lan", WG: "wg0"}
	if _, err := Sync(f, noDNS); err != nil {
		t.Fatal(err)
	}
	for key, rules := range f.chains {
		if strings.Contains(key, "HOMENET_PRE") || strings.Contains(key, "HOMENET_IN") {
			t.Errorf("chain %s survived a profile without DNS", key)
		}
		for _, r := range rules {
			if strings.Contains(r, "HOMENET_PRE") || strings.Contains(r, "HOMENET_IN ") || strings.HasSuffix(r, "HOMENET_IN") {
				t.Errorf("%s still jumps: %s", key, r)
			}
		}
	}
	for _, k := range []string{"iptables/filter/HOMENET_FWD", "ip6tables/filter/HOMENET6_FWD", "ip6tables/filter/HOMENET6_IN"} {
		if _, ok := f.chains[k]; !ok {
			t.Errorf("%s must stay", k)
		}
	}
	if f.chains["iptables/nat/PREROUTING"][0] != "-A PREROUTING -j stock_rule" {
		t.Error("stock rule lost")
	}
	if n, err := Sync(f, noDNS); err != nil || n != 0 {
		t.Errorf("second Sync: n=%d err=%v", n, err)
	}
}

func TestGuardChainsArePlanned(t *testing.T) {
	all := AllChains("br-lan", "wg0")
	for _, g := range Guard("br-lan") {
		found := false
		for _, c := range all {
			if reflect.DeepEqual(c, g) {
				found = true
			}
		}
		if !found {
			t.Errorf("guard chain %s differs from the planned one", g.Name)
		}
	}
}
