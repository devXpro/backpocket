package tunnel

import (
	"errors"
	"net"
	"net/netip"
	"strings"
	"testing"

	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"

	"github.com/devXpro/backpocket/internal/wgconf"
)

// recorder answers checks as on a clean router and records every command.
type recorder struct{ calls []string }

func (r *recorder) Run(name string, args ...string) (string, error) {
	line := name + " " + strings.Join(args, " ")
	switch {
	case strings.Contains(line, " -S HOMENET"), strings.Contains(line, " -C "), strings.HasPrefix(line, "ip link show"):
		return "", errors.New("missing")
	case strings.Contains(line, " -S "), line == "ip rule show":
		return "0:\tfrom all lookup local\n32766:\tfrom all lookup main", nil
	}
	r.calls = append(r.calls, line)
	return "", nil
}

func (r *recorder) index(t *testing.T, substr string) int {
	t.Helper()
	for i, c := range r.calls {
		if strings.Contains(c, substr) {
			return i
		}
	}
	t.Fatalf("no call contains %q in %v", substr, r.calls)
	return -1
}

type fakeDevice struct{ cfg wgtypes.Config }

func (d *fakeDevice) ConfigureDevice(_ string, c wgtypes.Config) error { d.cfg = c; return nil }
func (d *fakeDevice) Device(string) (*wgtypes.Device, error)          { return nil, errors.New("none") }

func profile(t *testing.T) *wgconf.Profile {
	t.Helper()
	priv, _ := wgtypes.GeneratePrivateKey()
	peer, _ := wgtypes.GeneratePrivateKey()
	return &wgconf.Profile{
		PrivateKey:    priv,
		Address:       netip.MustParsePrefix("10.5.5.2/32"),
		DNS:           netip.MustParseAddr("192.168.68.1"),
		MTU:           1420,
		PeerPublicKey: peer.PublicKey(),
		Endpoint:      "home.example.net:51820",
		AllowedIPs:    []netip.Prefix{netip.MustParsePrefix("10.5.5.0/24")},
	}
}

func TestUpOrderNeverLeaks(t *testing.T) {
	r, dev := &recorder{}, &fakeDevice{}
	resolve := func(string) (*net.UDPAddr, error) { return &net.UDPAddr{IP: net.IPv4(203, 0, 113, 1), Port: 51820}, nil }
	if err := Up(r, dev, resolve, Default(), profile(t)); err != nil {
		t.Fatal(err)
	}
	fw := r.index(t, "-I FORWARD 1 -j HOMENET_FWD")
	route := r.index(t, "route replace default dev wg0 table 100")
	kill := r.index(t, "unreachable pref 91")
	steer := r.index(t, "lookup 100 pref 90")
	if fw > route || route > kill || kill > steer {
		t.Errorf("order firewall=%d route=%d kill=%d steer=%d", fw, route, kill, steer)
	}
	r.index(t, "mtu 1380 up") // profile asks 1420, the cellular default 1380 wins
	if got := dev.cfg.Peers[0].AllowedIPs[0].String(); got != "0.0.0.0/0" {
		t.Errorf("peer AllowedIPs = %s, want a full tunnel", got)
	}
	if ka := *dev.cfg.Peers[0].PersistentKeepaliveInterval; ka != Default().Keepalive {
		t.Errorf("keepalive = %s", ka)
	}
}

func TestDownRemovesSteeringFirst(t *testing.T) {
	r := &recorder{}
	Down(r, Default())
	if r.index(t, "rule del iif br-lan lookup 100 pref 90") > r.index(t, "rule del iif br-lan unreachable pref 91") {
		t.Error("kill switch removed before the steering rule")
	}
	if r.index(t, "rule del iif br-lan unreachable pref 91") > r.index(t, "link del dev wg0") {
		t.Error("link removed before the kill switch")
	}
}

type addrRunner struct{ calls []string }

func (a *addrRunner) Run(name string, args ...string) (string, error) {
	line := name + " " + strings.Join(args, " ")
	a.calls = append(a.calls, line)
	switch line {
	case "ip -o -4 addr show dev br-lan scope global":
		return "6: br-lan    inet 192.168.0.1/24 brd 192.168.0.255 scope global br-lan\\       valid_lft forever preferred_lft forever", nil
	case "ip -o -6 addr show dev br-lan scope global":
		return "6: br-lan    inet6 2001:db8:7069:86ba::1/64 scope global dynamic \\       valid_lft 7000sec preferred_lft 3000sec", nil
	}
	return "", nil
}

func TestFlushLANTargetsOnlyLANPrefixes(t *testing.T) {
	a := &addrRunner{}
	got := FlushLAN(a, "br-lan")
	want := []string{"192.168.0.0/24", "2001:db8:7069:86ba::/64"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("flushed %v, want %v", got, want)
	}
	joined := strings.Join(a.calls, "\n")
	for _, c := range []string{"conntrack -D -f ipv4 -s 192.168.0.0/24", "conntrack -D -f ipv6 -s 2001:db8:7069:86ba::/64"} {
		if !strings.Contains(joined, c) {
			t.Errorf("missing %q in %v", c, a.calls)
		}
	}
	if strings.Contains(joined, "conntrack -F") {
		t.Error("must never flush the whole table")
	}
}

func TestEndpointFailureChangesNothing(t *testing.T) {
	r := &recorder{}
	resolve := func(string) (*net.UDPAddr, error) { return nil, errors.New("no DNS") }
	if err := Up(r, &fakeDevice{}, resolve, Default(), profile(t)); err == nil {
		t.Fatal("want an error")
	}
	if len(r.calls) != 0 {
		t.Errorf("nothing may run before the endpoint resolves, got %v", r.calls)
	}
}
