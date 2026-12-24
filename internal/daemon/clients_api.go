package daemon

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"time"

	"github.com/devXpro/backpocket/internal/clients"
	"github.com/devXpro/backpocket/internal/shaper"
)

// The clients endpoints never take d.mu: counting and limits stay apart from
// the tunnel, so a slow or failing command there cannot delay a switch.

const maxClientBody = 1024

// ClientsReply is GET /api/v1/clients.
type ClientsReply struct {
	IntervalS int            `json:"interval_s"`
	Limits    shaper.Status  `json:"limits"`
	Clients   []clients.View `json:"clients"`
}

func (d *Daemon) clientsOff(w http.ResponseWriter) bool {
	if d.Clients == nil {
		writeError(w, http.StatusNotFound, "not_found", "not found")
		return true
	}
	return false
}

func (d *Daemon) limitsStatus() shaper.Status {
	if d.Shaper == nil {
		return shaper.Status{State: shaper.StateOff, Accelerator: true}
	}
	return d.Shaper.Status()
}

func (d *Daemon) listClients(w http.ResponseWriter, r *http.Request) {
	if d.clientsOff(w) || !d.authed(w, r) {
		return
	}
	list := d.Clients.Clients()
	// The requester's own device, found like the limit floor below: its IP → MAC through the router's tables.
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		if mac := d.Clients.MACOf(host); mac != "" {
			for i := range list {
				list[i].Self = list[i].MAC == mac
			}
		}
	}
	writeJSON(w, http.StatusOK, ClientsReply{
		IntervalS: int(clients.Interval / time.Second),
		Limits:    d.limitsStatus(),
		Clients:   list,
	})
}

func (d *Daemon) resetClient(w http.ResponseWriter, r *http.Request) {
	if d.clientsOff(w) || !d.csrfOK(w, r) || !d.authed(w, r) {
		return
	}
	var req struct {
		MAC string `json:"mac"`
	}
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxClientBody)).Decode(&req)
	mac, ok := clients.NormalizeMAC(req.MAC)
	if err != nil || !ok {
		writeError(w, http.StatusBadRequest, "bad_request", `body must be {"mac": "AA:BB:CC:DD:EE:FF"}`)
		return
	}
	v, err := d.Clients.Reset(mac)
	switch {
	case errors.Is(err, clients.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", "client not found")
	case err != nil:
		d.Log.Printf("clients: reset %s: %v", mac, err)
		writeError(w, http.StatusInternalServerError, "internal", "cannot save: "+err.Error())
	default:
		d.Log.Printf("clients: counters of %s reset", mac)
		writeJSON(w, http.StatusOK, v)
	}
}

func (d *Daemon) limitClient(w http.ResponseWriter, r *http.Request) {
	if d.clientsOff(w) || !d.csrfOK(w, r) || !d.authed(w, r) {
		return
	}
	var req struct {
		MAC      string `json:"mac"`
		DownKbps *int   `json:"down_kbps"`
		UpKbps   *int   `json:"up_kbps"`
	}
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxClientBody)).Decode(&req)
	mac, ok := clients.NormalizeMAC(req.MAC)
	if err != nil || !ok || req.DownKbps == nil || req.UpKbps == nil {
		writeError(w, http.StatusBadRequest, "bad_request", `body must be {"mac": "…", "down_kbps": N, "up_kbps": N}`)
		return
	}
	l := clients.Limit{DownKbps: *req.DownKbps, UpKbps: *req.UpKbps}
	inRange := func(k int) bool { return k == 0 || k >= shaper.MinKbps && k <= shaper.MaxKbps }
	if !inRange(l.DownKbps) || !inRange(l.UpKbps) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "limit out of range", "code": "limit_out_of_range",
			"min_kbps": shaper.MinKbps, "max_kbps": shaper.MaxKbps})
		return
	}
	// The requester's own device may be limited (the owner's choice, 2026-12-23), but never so low that the app
	// or this page on it stops working: at least shaper.OwnMinKbps each limited way.
	if l != (clients.Limit{}) {
		ownOK := func(k int) bool { return k == 0 || k >= shaper.OwnMinKbps }
		if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil && d.Clients.MACOf(host) == mac &&
			(!ownOK(l.DownKbps) || !ownOK(l.UpKbps)) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "limit out of range for the device you are using",
				"code": "limit_out_of_range", "min_kbps": shaper.OwnMinKbps, "max_kbps": shaper.MaxKbps})
			return
		}
	}
	v, err := d.Clients.SetLimit(mac, l)
	if err != nil {
		d.Log.Printf("clients: limit %s: %v", mac, err)
		writeError(w, http.StatusInternalServerError, "internal", "cannot save: "+err.Error())
		return
	}
	d.Log.Printf("clients: limit of %s set to %d/%d kbit/s (down/up)", mac, l.DownKbps, l.UpKbps)
	if d.Shaper != nil {
		d.Shaper.Kick(true)
	}
	writeJSON(w, http.StatusOK, v)
}
