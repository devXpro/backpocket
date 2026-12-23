package discover

import "testing"

func TestParsers(t *testing.T) {
	proc := "Iface\tDestination\tGateway \tFlags\nwlan0\t00000000\t0100A8C0\t0003\nwlan0\t0000A8C0\t00000000\t0001\n"
	if got := parseProcRoute(proc); got != "192.168.0.1" {
		t.Errorf("proc: %q", got)
	}
	bsd := "   route to: default\ndestination: default\n       mask: default\n    gateway: 192.168.8.1\n  interface: en0\n"
	if got := parseBSDRoute(bsd); got != "192.168.8.1" {
		t.Errorf("bsd: %q", got)
	}
	win := "IPv4 Route Table\n===\nActive Routes:\nNetwork Destination        Netmask          Gateway       Interface  Metric\n          0.0.0.0          0.0.0.0      192.168.0.1    192.168.0.100     35\n"
	if got := parseWindowsRoute(win); got != "192.168.0.1" {
		t.Errorf("windows: %q", got)
	}
	if c := Candidates(); c[len(c)-1] != StockAddress {
		t.Errorf("candidates %v", c)
	}
}
