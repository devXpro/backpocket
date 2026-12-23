// Package wgconf parses the wg-quick style client configuration that a
// WireGuard server (here: a TP-Link Deco) exports for one client.
//
// Only the fields Backpocket needs are kept. Hooks (PreUp, PostUp, ...), Table,
// FwMark, SaveConfig and other wg-quick extras are ignored on purpose:
// Backpocket never runs commands taken from a profile.
//
// Parse errors never repeat text from the configuration: a key pasted into the
// wrong field must not come back in an error message, a log line or an API
// response. They name the line and the field instead.
package wgconf

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
)

// Profile is one parsed client configuration with a single peer.
type Profile struct {
	PrivateKey    wgtypes.Key
	Address       netip.Prefix // first IPv4 address of the interface
	DNS           netip.Addr   // first IPv4 DNS server; invalid if none
	MTU           int          // 0 when the profile does not set it
	PeerPublicKey wgtypes.Key
	PresharedKey  *wgtypes.Key // nil when absent
	Endpoint      string       // host:port as written; host may be a DNS name
	AllowedIPs    []netip.Prefix
	Keepalive     time.Duration // 0 when not set
}

// Summary is the part of a Profile that is safe to log or return over the API.
// It never contains the private or preshared key.
type Summary struct {
	Address       string   `json:"address"`
	DNS           string   `json:"dns,omitempty"`
	MTU           int      `json:"mtu,omitempty"`
	PeerPublicKey string   `json:"peer_public_key"`
	HasPSK        bool     `json:"has_preshared_key"`
	Endpoint      string   `json:"endpoint"`
	AllowedIPs    []string `json:"allowed_ips"`
	Keepalive     int      `json:"persistent_keepalive_s,omitempty"`
	FullTunnel    bool     `json:"full_tunnel"`
}

// Errors that Parse wraps, so callers can tell these cases apart.
var (
	// ErrTooManyPeers means the configuration has more than one [Peer].
	ErrTooManyPeers = errors.New("more than one [Peer]")
	// ErrMissingField means a required section or field is missing.
	ErrMissingField = errors.New("missing field")
)

// fieldNames maps the keys Parse understands to their usual spelling. Error
// messages name a field only through this map.
var fieldNames = map[string]string{
	"privatekey": "PrivateKey", "address": "Address", "dns": "DNS", "mtu": "MTU",
	"publickey": "PublicKey", "presharedkey": "PresharedKey", "endpoint": "Endpoint",
	"allowedips": "AllowedIPs", "persistentkeepalive": "PersistentKeepalive",
}

// Value errors of setInterface and setPeer. They are fixed texts on purpose:
// the parsers underneath (netip, strconv, net) quote their input.
var (
	errKey       = errors.New("not a WireGuard key")
	errPrefix    = errors.New("not an IP address or prefix")
	errMTU       = errors.New("must be 1280..1500")
	errEndpoint  = errors.New("must be host:port")
	errKeepalive = errors.New("must be 0..65535 or off")
)

var fullTunnelV4 = netip.MustParsePrefix("0.0.0.0/0")

// FullTunnel reports whether the peer's AllowedIPs cover all of IPv4.
func (p *Profile) FullTunnel() bool {
	for _, a := range p.AllowedIPs {
		if a == fullTunnelV4 {
			return true
		}
	}
	return false
}

// Summary returns the redacted view of the profile.
func (p *Profile) Summary() Summary {
	s := Summary{
		Address:       p.Address.String(),
		MTU:           p.MTU,
		PeerPublicKey: p.PeerPublicKey.String(),
		HasPSK:        p.PresharedKey != nil,
		Endpoint:      p.Endpoint,
		Keepalive:     int(p.Keepalive / time.Second),
		FullTunnel:    p.FullTunnel(),
	}
	if p.DNS.IsValid() {
		s.DNS = p.DNS.String()
	}
	for _, a := range p.AllowedIPs {
		s.AllowedIPs = append(s.AllowedIPs, a.String())
	}
	return s
}

// Parse reads a wg-quick style configuration. It expects exactly one
// [Interface] and exactly one [Peer] section.
func Parse(r io.Reader) (*Profile, error) {
	var (
		p                 Profile
		section           string
		ifaces, peers     int
		havePriv, havePub bool
	)
	sc := bufio.NewScanner(r)
	lineNo := 0
	for sc.Scan() {
		lineNo++
		text := sc.Text()
		if lineNo == 1 {
			text = strings.TrimPrefix(text, "\ufeff") // byte order mark of Windows editors
		}
		line := strings.TrimSpace(stripComment(text))
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.ToLower(strings.TrimSpace(line[1 : len(line)-1]))
			switch section {
			case "interface":
				if ifaces++; ifaces > 1 {
					return nil, fmt.Errorf("line %d: more than one [Interface]", lineNo)
				}
			case "peer":
				if peers++; peers > 1 {
					return nil, fmt.Errorf("line %d: %w", lineNo, ErrTooManyPeers)
				}
			default:
				return nil, fmt.Errorf("line %d: unknown section", lineNo)
			}
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			return nil, fmt.Errorf("line %d: expected key = value", lineNo)
		}
		key = strings.ToLower(strings.TrimSpace(key))
		value = strings.TrimSpace(value)
		var err error
		switch section {
		case "interface":
			err = p.setInterface(key, value, &havePriv)
		case "peer":
			err = p.setPeer(key, value, &havePub)
		default:
			return nil, fmt.Errorf("line %d: key outside of a section", lineNo)
		}
		if err != nil {
			return nil, fmt.Errorf("line %d: invalid %s: %w", lineNo, fieldNames[key], err)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}

	switch {
	case ifaces == 0:
		return nil, fmt.Errorf("%w: [Interface]", ErrMissingField)
	case peers == 0:
		return nil, fmt.Errorf("%w: [Peer]", ErrMissingField)
	case !havePriv:
		return nil, fmt.Errorf("%w: [Interface] PrivateKey", ErrMissingField)
	case !p.Address.IsValid():
		return nil, fmt.Errorf("%w: [Interface] IPv4 Address", ErrMissingField)
	case !havePub:
		return nil, fmt.Errorf("%w: [Peer] PublicKey", ErrMissingField)
	case p.Endpoint == "":
		return nil, fmt.Errorf("%w: [Peer] Endpoint", ErrMissingField)
	}
	return &p, nil
}

func (p *Profile) setInterface(key, value string, havePriv *bool) error {
	switch key {
	case "privatekey":
		k, err := wgtypes.ParseKey(value)
		if err != nil {
			return errKey
		}
		p.PrivateKey, *havePriv = k, true
	case "address":
		for _, item := range splitList(value) {
			prefix, err := parsePrefixOrAddr(item)
			if err != nil {
				return errPrefix
			}
			if prefix.Addr().Is4() && !p.Address.IsValid() {
				p.Address = prefix
			}
		}
	case "dns":
		for _, item := range splitList(value) {
			addr, err := netip.ParseAddr(item)
			if err != nil {
				continue // search domains are allowed in wg-quick; skip them
			}
			if addr.Is4() && !p.DNS.IsValid() {
				p.DNS = addr
			}
		}
	case "mtu":
		mtu, err := strconv.Atoi(value)
		if err != nil || mtu < 1280 || mtu > 1500 {
			return errMTU
		}
		p.MTU = mtu
	}
	return nil
}

func (p *Profile) setPeer(key, value string, havePub *bool) error {
	switch key {
	case "publickey":
		k, err := wgtypes.ParseKey(value)
		if err != nil {
			return errKey
		}
		p.PeerPublicKey, *havePub = k, true
	case "presharedkey":
		k, err := wgtypes.ParseKey(value)
		if err != nil {
			return errKey
		}
		p.PresharedKey = &k
	case "endpoint":
		host, port, err := net.SplitHostPort(value)
		if err != nil {
			return errEndpoint
		}
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 || host == "" {
			return errEndpoint
		}
		p.Endpoint = value
	case "allowedips":
		for _, item := range splitList(value) {
			prefix, err := netip.ParsePrefix(item)
			if err != nil {
				return errPrefix
			}
			p.AllowedIPs = append(p.AllowedIPs, prefix.Masked())
		}
	case "persistentkeepalive":
		if strings.EqualFold(value, "off") {
			return nil
		}
		s, err := strconv.Atoi(value)
		if err != nil || s < 0 || s > 65535 {
			return errKeepalive
		}
		p.Keepalive = time.Duration(s) * time.Second
	}
	return nil
}

func stripComment(s string) string {
	if i := strings.IndexAny(s, "#;"); i >= 0 {
		return s[:i]
	}
	return s
}

func splitList(s string) []string {
	var out []string
	for _, item := range strings.Split(s, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}

// parsePrefixOrAddr accepts "10.5.5.2/32" or a bare "10.5.5.2" (taken as /32 or /128).
func parsePrefixOrAddr(s string) (netip.Prefix, error) {
	if strings.Contains(s, "/") {
		return netip.ParsePrefix(s)
	}
	addr, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Prefix{}, err
	}
	return netip.PrefixFrom(addr, addr.BitLen()), nil
}
