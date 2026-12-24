package daemon

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devXpro/backpocket/internal/clients"
	"github.com/devXpro/backpocket/internal/shaper"
)

// stations answers the tracker's commands: one iPhone on wlan2, nothing else.
type stations struct{ dump string }

func (s *stations) Run(name string, args ...string) (string, error) {
	switch {
	case name == "iw" && args[1] == "wlan2":
		return s.dump, nil
	case name == "uci" && strings.Join(args, " ") == "-q show wireless":
		return "wireless.main_2g.ifname='wlan0'\nwireless.main_5g.ifname='wlan2'", nil
	case name == "date":
		return "+0100", nil
	}
	return "", errors.New("not here")
}

const (
	phone = "AA:BB:CC:00:00:01"
	other = "AA:BB:CC:00:00:02"
)

// withClients adds the tracker and the shaper; the test's requests come from
// 192.0.2.1 (httptest), which the ARP table maps to other.
func withClients(t *testing.T) *env {
	t.Helper()
	e := newEnv(t)
	st := &stations{dump: "Station aa:bb:cc:00:00:01 (on wlan2)\n\trx bytes:\t100\n\ttx bytes:\t200\n\tconnected time:\t1 seconds"}
	arp := filepath.Join(e.dir, "arp")
	if err := os.WriteFile(arp, []byte("IP address HW type Flags HW address Mask Device\n192.0.2.1 0x1 0x2 aa:bb:cc:00:00:02 * br-lan\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tr := &clients.Tracker{Runner: st, Path: filepath.Join(e.dir, "clients.json"), ARPPath: arp, Now: e.d.Now, Log: log.New(io.Discard, "", 0)}
	tr.Load()
	tr.Poll()
	st.dump = "Station aa:bb:cc:00:00:01 (on wlan2)\n\trx bytes:\t1100\n\ttx bytes:\t5200\n\tconnected time:\t3 seconds"
	tr.Poll() // the same instant: counted, no speed
	e.d.Clients = tr
	e.d.Shaper = &shaper.Shaper{Log: e.d.Log}
	e.h = e.d.Handler(host)
	return e
}

func (e *env) clientList() ClientsReply {
	e.t.Helper()
	rec := e.do(req{method: http.MethodGet, path: "/api/v1/clients"})
	var out ClientsReply
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
		e.t.Fatalf("clients: %d %s", rec.Code, rec.Body)
	}
	return out
}

func TestClientsAbsentIsNotFound(t *testing.T) {
	e := newEnv(t) // as an older build: the app hides the features
	wantError(t, e.do(req{method: http.MethodGet, path: "/api/v1/clients"}), http.StatusNotFound, "not_found")
	wantError(t, e.json(http.MethodPost, "/api/v1/clients/limit", map[string]any{"mac": phone, "down_kbps": 1000, "up_kbps": 0}), http.StatusNotFound, "not_found")
}

func TestClientsGuards(t *testing.T) {
	e := withClients(t)
	wantError(t, e.do(req{method: http.MethodGet, path: "/api/v1/clients", noCookie: true}), http.StatusUnauthorized, "login_required")
	wantError(t, e.do(req{method: http.MethodGet, path: "/api/v1/clients", host: "evil.example:9191"}), http.StatusMisdirectedRequest, "unknown_host")
	body := strings.NewReader(`{"mac":"` + phone + `"}`)
	wantError(t, e.do(req{method: http.MethodPost, path: "/api/v1/clients/reset", body: body, noCSRF: true}), http.StatusForbidden, "missing_header")
	body = strings.NewReader(`{"mac":"` + phone + `","down_kbps":1000,"up_kbps":0}`)
	wantError(t, e.do(req{method: http.MethodPost, path: "/api/v1/clients/limit", body: body, noCookie: true}), http.StatusUnauthorized, "login_required")
	wantError(t, e.do(req{method: http.MethodPut, path: "/api/v1/clients/limit"}), http.StatusNotFound, "not_found")
}

func TestClientsList(t *testing.T) {
	e := withClients(t)
	rec := e.do(req{method: http.MethodGet, path: "/api/v1/clients"})
	var raw map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	c := raw["clients"].([]any)[0].(map[string]any)
	for _, k := range []string{"mac", "online", "iface", "band", "guest", "down_bytes_per_s", "up_bytes_per_s", "today", "month", "counting_since"} {
		if _, ok := c[k]; !ok {
			t.Errorf("field %s missing: %s", k, rec.Body)
		}
	}
	for _, k := range []string{"limit", "name"} {
		if _, ok := c[k]; ok {
			t.Errorf("field %s present: %s", k, rec.Body)
		}
	}
	out := e.clientList()
	v := out.Clients[0]
	if out.IntervalS != 2 || out.Limits != (shaper.Status{State: "off", Accelerator: true}) || len(out.Clients) != 1 {
		t.Fatalf("reply %+v", out)
	}
	if v.MAC != phone || !v.Online || v.Iface != "wlan2" || v.Band != "5g" || v.Today != (clients.Amount{Down: 5200, Up: 1100}) ||
		v.Month != v.Today || v.CountingSince != "2026-11-30T23:00:00Z" {
		t.Fatalf("client %+v", v)
	}
}

// "self" marks the device whose IP sent the request (192.0.2.1 here) and no other.
func TestClientsListMarksTheRequester(t *testing.T) {
	e := withClients(t)
	// 192.0.2.1 is other in the ARP table: not a listed device, so nothing is self and the field is absent.
	if rec := e.do(req{method: http.MethodGet, path: "/api/v1/clients"}); strings.Contains(rec.Body.String(), `"self"`) {
		t.Errorf("self without the requester among the devices: %s", rec.Body)
	}
	arp := "IP address HW type Flags HW address Mask Device\n192.0.2.1 0x1 0x2 aa:bb:cc:00:00:01 * br-lan\n"
	if err := os.WriteFile(filepath.Join(e.dir, "arp"), []byte(arp), 0o600); err != nil {
		t.Fatal(err)
	}
	if v := e.clientList().Clients; len(v) != 1 || v[0].MAC != phone || !v[0].Self {
		t.Errorf("the requester's device is not self: %+v", v)
	}
	// Another IP never makes the phone self.
	arp = "IP address HW type Flags HW address Mask Device\n192.0.2.9 0x1 0x2 aa:bb:cc:00:00:01 * br-lan\n"
	if err := os.WriteFile(filepath.Join(e.dir, "arp"), []byte(arp), 0o600); err != nil {
		t.Fatal(err)
	}
	if v := e.clientList().Clients; len(v) != 1 || v[0].Self {
		t.Errorf("self for another IP's device: %+v", v)
	}
	// Reset and limit answer one Client without self.
	if rec := e.json(http.MethodPost, "/api/v1/clients/reset", map[string]string{"mac": phone}); strings.Contains(rec.Body.String(), `"self"`) {
		t.Errorf("reset says self: %s", rec.Body)
	}
}

func TestClientsReset(t *testing.T) {
	e := withClients(t)
	for _, body := range []string{`{"mac":"nope"}`, `{}`, `not json`, `{"mac":"aa:bb:cc"}`} {
		wantError(t, e.do(req{method: http.MethodPost, path: "/api/v1/clients/reset", body: strings.NewReader(body), ctype: "application/json"}), http.StatusBadRequest, "bad_request")
	}
	wantError(t, e.json(http.MethodPost, "/api/v1/clients/reset", map[string]string{"mac": other}), http.StatusNotFound, "not_found")
	rec := e.json(http.MethodPost, "/api/v1/clients/reset", map[string]string{"mac": strings.ToLower(phone)})
	var v clients.View
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &v) != nil || v.MAC != phone || v.Today != (clients.Amount{}) ||
		v.Month != (clients.Amount{}) || v.CountingSince != "2026-12-03T15:00:00Z" {
		t.Fatalf("reset: %d %s", rec.Code, rec.Body)
	}
}

func TestClientsLimit(t *testing.T) {
	e := withClients(t)
	for _, body := range []string{`{"mac":"nope","down_kbps":1000,"up_kbps":0}`, `{"mac":"` + phone + `","down_kbps":1000}`,
		`{"mac":"` + phone + `","up_kbps":1000}`, `{"mac":"` + phone + `","down_kbps":"1000","up_kbps":0}`, `[]`} {
		wantError(t, e.do(req{method: http.MethodPost, path: "/api/v1/clients/limit", body: strings.NewReader(body), ctype: "application/json"}), http.StatusBadRequest, "bad_request")
	}
	for _, l := range [][2]int{{99, 0}, {0, 1_000_001}, {-1, 0}} {
		rec := e.json(http.MethodPost, "/api/v1/clients/limit", map[string]any{"mac": phone, "down_kbps": l[0], "up_kbps": l[1]})
		wantError(t, rec, http.StatusBadRequest, "limit_out_of_range")
		var body struct{ MinKbps, MaxKbps int }
		if json.Unmarshal(rec.Body.Bytes(), &struct {
			MinKbps *int `json:"min_kbps"`
			MaxKbps *int `json:"max_kbps"`
		}{&body.MinKbps, &body.MaxKbps}) != nil || body.MinKbps != 100 || body.MaxKbps != 1_000_000 {
			t.Errorf("range: %s", rec.Body)
		}
	}
	// The requester's own device (192.0.2.1 is other in the ARP table): limits from 500 kbit/s each way only.
	for _, l := range [][2]int{{499, 0}, {0, 256}, {5000, 100}} {
		rec := e.json(http.MethodPost, "/api/v1/clients/limit", map[string]any{"mac": strings.ToLower(other), "down_kbps": l[0], "up_kbps": l[1]})
		wantError(t, rec, http.StatusBadRequest, "limit_out_of_range")
		if !strings.Contains(rec.Body.String(), `"min_kbps":500`) {
			t.Errorf("own device %v: %s", l, rec.Body)
		}
	}
	if rec := e.json(http.MethodPost, "/api/v1/clients/limit", map[string]any{"mac": other, "down_kbps": 500, "up_kbps": 0}); rec.Code != http.StatusOK {
		t.Fatalf("own device at 500: %d %s", rec.Code, rec.Body)
	}
	// Removing a limit from it is allowed.
	if rec := e.json(http.MethodPost, "/api/v1/clients/limit", map[string]any{"mac": other, "down_kbps": 0, "up_kbps": 0}); rec.Code != http.StatusOK {
		t.Fatalf("removing on the own device: %d %s", rec.Code, rec.Body)
	}

	rec := e.json(http.MethodPost, "/api/v1/clients/limit", map[string]any{"mac": strings.ToLower(phone), "down_kbps": 5000, "up_kbps": 256})
	var v clients.View
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &v) != nil || v.Limit == nil || *v.Limit != (clients.Limit{DownKbps: 5000, UpKbps: 256}) {
		t.Fatalf("limit: %d %s", rec.Code, rec.Body)
	}
	// A MAC never seen: allowed, listed with its limit.
	if rec := e.json(http.MethodPost, "/api/v1/clients/limit", map[string]any{"mac": "AA:BB:CC:00:00:03", "down_kbps": 0, "up_kbps": 1000000}); rec.Code != http.StatusOK {
		t.Fatalf("unseen: %d %s", rec.Code, rec.Body)
	}
	if l := e.clientList().Clients; len(l) != 2 || l[0].MAC != phone || l[1].Limit == nil || l[1].Online {
		t.Fatalf("list %+v", l)
	}

	// The file cannot be written: 500, and nothing changed.
	e.d.Clients.Path = filepath.Join(e.dir, "missing", "clients.json")
	wantError(t, e.json(http.MethodPost, "/api/v1/clients/limit", map[string]any{"mac": phone, "down_kbps": 0, "up_kbps": 0}), http.StatusInternalServerError, "internal")
	wantError(t, e.json(http.MethodPost, "/api/v1/clients/reset", map[string]any{"mac": phone}), http.StatusInternalServerError, "internal")
	if l := e.clientList().Clients; l[0].Limit == nil || l[0].Today.Down != 5200 {
		t.Fatalf("changed after a failed save: %+v", l[0])
	}
}
