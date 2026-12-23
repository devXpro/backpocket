package flow

import (
	"strings"
	"testing"
)

func TestCompareVersions(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
	}{
		{"1.0.0", "1.0.0", 0}, {"v1.0.0", "1.0.0", 0}, {"1.0.0", "1.0.1", -1}, {"1.10.0", "1.9.9", 1},
		{"1.0.0-beta.1", "1.0.0", -1}, {"1.0.0-beta.2", "1.0.0-beta.10", -1}, {"1.0.0-alpha", "1.0.0-beta", -1},
		{"dev", "1.0.0", -1}, {"unknown", "0.0.0-dev", -1}, {"2.0.0", "garbage", 1},
	} {
		if got := compareVersions(c.a, c.b); got != c.want {
			t.Errorf("compare(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

func TestRedact(t *testing.T) {
	in := `PrivateKey = c2VjcmV0c2VjcmV0c2VjcmV0c2VjcmV0c2VjcmV0MDA=
{"password":"hunter2","token": "abc","endpoint":"home.example.net:51820"}
login: ok from 192.168.0.100 session 0123456789abcdef0123456789abcdef
peer qVX2c9+2bpOGPEPZTSjpb1y9ufMUWE7h7CY0nq7I0gE= handshake ok`
	out := Redact(in)
	for _, secret := range []string{"c2VjcmV0", "hunter2", "abc\"", "home.example.net", "0123456789abcdef0123", "qVX2c9"} {
		if strings.Contains(out, secret) {
			t.Errorf("%q survived:\n%s", secret, out)
		}
	}
	if !strings.Contains(out, "login: ok from 192.168.0.100") {
		t.Errorf("too much removed:\n%s", out)
	}
}
