// Package discover finds where the router may be: this computer's default
// gateway, then the U60 Pro's stock address.
package discover

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/hex"
	"net"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/devXpro/backpocket/internal/setup/sysexec"
)

// StockAddress is the U60 Pro's address out of the box.
const StockAddress = "192.168.0.1"

// Candidates returns the hosts to try, the default gateway first, without
// repeats.
func Candidates() []string {
	var out []string
	if gw := Gateway(); gw != "" && gw != StockAddress {
		out = append(out, gw)
	}
	return append(out, StockAddress)
}

// Gateway returns the IPv4 default gateway, or "" when it can't tell.
func Gateway() string {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	switch runtime.GOOS {
	case "linux":
		b, err := os.ReadFile("/proc/net/route")
		if err != nil {
			return ""
		}
		return parseProcRoute(string(b))
	case "darwin":
		out, err := sysexec.Command(ctx, "route", "-n", "get", "default").Output()
		if err != nil {
			return ""
		}
		return parseBSDRoute(string(out))
	case "windows":
		out, err := sysexec.Command(ctx, "route", "print", "-4", "0.0.0.0").Output()
		if err != nil {
			return ""
		}
		return parseWindowsRoute(string(out))
	}
	return ""
}

func parseProcRoute(text string) string {
	sc := bufio.NewScanner(strings.NewReader(text))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 3 || f[1] != "00000000" {
			continue
		}
		raw, err := hex.DecodeString(f[2])
		if err != nil || len(raw) != 4 {
			continue
		}
		ip := make(net.IP, 4)
		binary.LittleEndian.PutUint32(ip, binary.BigEndian.Uint32(raw))
		if !ip.Equal(net.IPv4zero) {
			return ip.String()
		}
	}
	return ""
}

func parseBSDRoute(text string) string {
	sc := bufio.NewScanner(strings.NewReader(text))
	for sc.Scan() {
		k, v, ok := strings.Cut(strings.TrimSpace(sc.Text()), ":")
		if ok && k == "gateway" {
			if ip := net.ParseIP(strings.TrimSpace(v)); ip != nil && ip.To4() != nil {
				return ip.String()
			}
		}
	}
	return ""
}

func parseWindowsRoute(text string) string {
	sc := bufio.NewScanner(strings.NewReader(text))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) >= 3 && f[0] == "0.0.0.0" && f[1] == "0.0.0.0" {
			if ip := net.ParseIP(f[2]); ip != nil && ip.To4() != nil {
				return ip.String()
			}
		}
	}
	return ""
}
