package wgconf

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
)

func keys(t *testing.T) (priv, pub, psk wgtypes.Key) {
	t.Helper()
	var err error
	if priv, err = wgtypes.GeneratePrivateKey(); err != nil {
		t.Fatal(err)
	}
	peer, err := wgtypes.GeneratePrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	if psk, err = wgtypes.GenerateKey(); err != nil {
		t.Fatal(err)
	}
	return priv, peer.PublicKey(), psk
}

func TestParseDecoStyle(t *testing.T) {
	priv, pub, psk := keys(t)
	conf := fmt.Sprintf(`# exported by Deco
[Interface]
PrivateKey = %s
Address = 10.5.5.2/32, fd00::2/128
DNS = 192.168.68.1, home.lan
MTU = 1420

[Peer]
PublicKey = %s
PresharedKey = %s
AllowedIPs = 0.0.0.0/0, ::/0
Endpoint = home.example.net:51820
PersistentKeepalive = 25
`, priv, pub, psk)

	p, err := Parse(strings.NewReader(conf))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if got := p.Address.String(); got != "10.5.5.2/32" {
		t.Errorf("Address = %s", got)
	}
	if got := p.DNS.String(); got != "192.168.68.1" {
		t.Errorf("DNS = %s", got)
	}
	if p.MTU != 1420 || p.Keepalive != 25*time.Second {
		t.Errorf("MTU/keepalive = %d/%s", p.MTU, p.Keepalive)
	}
	if p.PrivateKey != priv || p.PeerPublicKey != pub || p.PresharedKey == nil || *p.PresharedKey != psk {
		t.Error("keys not parsed")
	}
	if !p.FullTunnel() {
		t.Error("expected a full tunnel")
	}
	if p.Endpoint != "home.example.net:51820" {
		t.Errorf("Endpoint = %s", p.Endpoint)
	}
}

func TestSummaryHasNoSecrets(t *testing.T) {
	priv, pub, psk := keys(t)
	conf := fmt.Sprintf("[Interface]\nPrivateKey=%s\nAddress=10.5.5.2\n[Peer]\nPublicKey=%s\nPresharedKey=%s\nEndpoint=1.2.3.4:51820\nAllowedIPs=0.0.0.0/0\n", priv, pub, psk)
	p, err := Parse(strings.NewReader(conf))
	if err != nil {
		t.Fatal(err)
	}
	s := fmt.Sprintf("%+v", p.Summary())
	if strings.Contains(s, priv.String()) || strings.Contains(s, psk.String()) {
		t.Fatal("summary leaks a secret key")
	}
	if !p.Summary().HasPSK || p.Summary().Address != "10.5.5.2/32" {
		t.Errorf("summary = %+v", p.Summary())
	}
}

func TestParseErrors(t *testing.T) {
	priv, pub, _ := keys(t)
	ok := func(extraPeer string) string {
		return fmt.Sprintf("[Interface]\nPrivateKey=%s\nAddress=10.5.5.2/32\n[Peer]\nPublicKey=%s\nEndpoint=1.2.3.4:51820\n%s", priv, pub, extraPeer)
	}
	cases := map[string]string{
		"no peer":        fmt.Sprintf("[Interface]\nPrivateKey=%s\nAddress=10.5.5.2/32\n", priv),
		"two peers":      ok(fmt.Sprintf("[Peer]\nPublicKey=%s\nEndpoint=5.6.7.8:1\n", pub)),
		"bad key":        "[Interface]\nPrivateKey=nope\n",
		"ipv6 only":      fmt.Sprintf("[Interface]\nPrivateKey=%s\nAddress=fd00::2/128\n[Peer]\nPublicKey=%s\nEndpoint=1.2.3.4:1\n", priv, pub),
		"bad endpoint":   fmt.Sprintf("[Interface]\nPrivateKey=%s\nAddress=10.5.5.2/32\n[Peer]\nPublicKey=%s\nEndpoint=1.2.3.4\n", priv, pub),
		"bad mtu":        ok("") + "[Interface]\nMTU=9000\n",
		"unknown header": ok("") + "[Foo]\n",
	}
	for name, conf := range cases {
		if _, err := Parse(strings.NewReader(conf)); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
	if _, err := Parse(strings.NewReader(ok("AllowedIPs = 0.0.0.0/0\nPostUp = rm -rf /\n"))); err != nil {
		t.Errorf("hooks must be ignored, got %v", err)
	}
}

func TestParseErrorClasses(t *testing.T) {
	priv, pub, _ := keys(t)
	iface := fmt.Sprintf("[Interface]\nPrivateKey=%s\nAddress=10.5.5.2/32\n", priv)
	peer := fmt.Sprintf("[Peer]\nPublicKey=%s\nEndpoint=1.2.3.4:51820\n", pub)
	cases := []struct {
		name, conf string
		want       error // nil: an error that is neither class
	}{
		{"second peer", iface + peer + peer, ErrTooManyPeers},
		{"no peer", iface, ErrMissingField},
		{"no interface", peer, ErrMissingField},
		{"no private key", "[Interface]\nAddress=10.5.5.2/32\n" + peer, ErrMissingField},
		{"ipv6 only", fmt.Sprintf("[Interface]\nPrivateKey=%s\nAddress=fd00::2/128\n", priv) + peer, ErrMissingField},
		{"no public key", iface + "[Peer]\nEndpoint=1.2.3.4:51820\n", ErrMissingField},
		{"no endpoint", iface + fmt.Sprintf("[Peer]\nPublicKey=%s\n", pub), ErrMissingField},
		{"two interfaces", iface + iface + peer, nil},
		{"bad key", "[Interface]\nPrivateKey=nope\n", nil},
		{"garbage", "hello world", nil},
		{"empty", "", ErrMissingField},
	}
	for _, c := range cases {
		_, err := Parse(strings.NewReader(c.conf))
		switch {
		case err == nil:
			t.Errorf("%s: expected an error", c.name)
		case c.want != nil && !errors.Is(err, c.want):
			t.Errorf("%s: %v, want %v", c.name, err, c.want)
		case c.want == nil && (errors.Is(err, ErrTooManyPeers) || errors.Is(err, ErrMissingField)):
			t.Errorf("%s: %v must be a plain invalid config", c.name, err)
		}
	}
}

// A key pasted into the wrong field must never come back in an error.
func TestParseErrorsNeverQuoteTheConfig(t *testing.T) {
	priv, pub, psk := keys(t)
	secrets := []string{priv.String(), psk.String()}
	var confs []string
	for _, s := range secrets {
		for _, field := range []string{"Address", "DNS", "MTU", "Endpoint", "AllowedIPs", "PersistentKeepalive", "PublicKey"} {
			confs = append(confs, fmt.Sprintf("[Interface]\nPrivateKey=%s\nAddress=10.5.5.2/32\n[Peer]\nPublicKey=%s\nEndpoint=1.2.3.4:1\n%s = %s x\n", priv, pub, field, s))
		}
		confs = append(confs,
			s+"\n[Interface]\n",                             // before any section
			"[Interface]\n"+s+"\n",                          // a bare key line
			"[Interface]\n["+s+"]\n",                        // as a section name
			fmt.Sprintf("[Interface]\nPrivateKey=%sx\n", s), // damaged key
		)
	}
	for _, conf := range confs {
		_, err := Parse(strings.NewReader(conf))
		if err == nil {
			continue // e.g. a key as DNS value: skipped like a search domain
		}
		for _, s := range secrets {
			if strings.Contains(err.Error(), s) || strings.Contains(err.Error(), strings.TrimRight(s, "=")) ||
				strings.Contains(strings.ToLower(err.Error()), strings.ToLower(strings.TrimRight(s, "="))) {
				t.Fatalf("error quotes a secret: %v", err)
			}
		}
	}
}

func TestParseByteOrderMarkAndCRLF(t *testing.T) {
	priv, pub, _ := keys(t)
	conf := fmt.Sprintf("\ufeff[Interface]\r\nPrivateKey = %s\r\nAddress = 10.5.5.2/32\r\n[Peer]\r\nPublicKey = %s\r\nEndpoint = 1.2.3.4:51820\r\n", priv, pub)
	p, err := Parse(strings.NewReader(conf))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if p.PrivateKey != priv || p.Endpoint != "1.2.3.4:51820" {
		t.Errorf("parsed %+v", p.Summary())
	}
}
