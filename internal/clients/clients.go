// Package clients counts each Wi-Fi client's traffic from the Wi-Fi driver's
// station counters (the only truthful per-client numbers on the U60 Pro: the
// IPA hardware offload hides forwarded traffic from netdev counters, conntrack
// and iptables). It polls `iw dev X station dump`, turns the raw counters into
// deltas, keeps today's and this period's totals per MAC, the live speed, the
// owner's speed limits, and persists them to one JSON file.
//
// Nothing here touches the tunnel: a failure only costs counts.
package clients

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/devXpro/backpocket/internal/atomicfile"
)

// Runner runs a command and returns its combined output.
type Runner interface {
	Run(name string, args ...string) (string, error)
}

// Timings and bounds.
const (
	Interval        = 2 * time.Second  // station poll
	SaveEvery       = 10 * time.Minute // periodic save
	ifacesEvery     = time.Minute      // uci wireless interfaces
	namesEvery      = time.Minute      // router names
	clockEvery      = time.Hour        // UTC offset and the monthly clear day
	keepFor         = 62 * 24 * time.Hour
	maxEntries      = 512
	assocSlack      = 5 // seconds of tolerance when matching an association
	firstSightSlack = 2 * time.Second
)

// sane is the earliest wall clock the tracker trusts for day and period
// rollovers: right after a boot the router's clock may still be unset.
var sane = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// ErrNotFound means the MAC has never been seen nor configured.
var ErrNotFound = errors.New("client not found")

// Amount is a pair of byte counts: down = router → device, up = device → router.
type Amount struct {
	Down uint64 `json:"down"`
	Up   uint64 `json:"up"`
}

// Limit is a speed limit in kbit/s per direction; 0 = unlimited.
type Limit struct {
	DownKbps int `json:"down_kbps"`
	UpKbps   int `json:"up_kbps"`
}

// View is a client as the API shows it.
type View struct {
	MAC           string `json:"mac"`
	Name          string `json:"name,omitempty"`
	Online        bool   `json:"online"`
	Iface         string `json:"iface"`
	Band          string `json:"band"`
	Guest         bool   `json:"guest"`
	DownBps       uint64 `json:"down_bytes_per_s"`
	UpBps         uint64 `json:"up_bytes_per_s"`
	Today         Amount `json:"today"`
	Month         Amount `json:"month"`
	CountingSince string `json:"counting_since"`
	Limit         *Limit `json:"limit,omitempty"`
	Self          bool   `json:"self,omitempty"` // the device sending the request; set by the API's list only
}

// entry is one MAC's persisted record.
type entry struct {
	MAC      string    `json:"mac"`
	LastSeen time.Time `json:"last_seen,omitzero"`
	Updated  time.Time `json:"updated_at,omitzero"` // last reset or limit change
	Day      string    `json:"day"`                 // local date Today belongs to
	Today    Amount    `json:"today"`
	Period   string    `json:"period"` // local date the monthly period started
	Month    Amount    `json:"month"`
	ResetAt  time.Time `json:"reset_at,omitzero"`
	Limit    *Limit    `json:"limit,omitempty"`
}

// raw is the last station counter reading of one (interface, MAC).
type raw struct {
	Iface     string    `json:"iface"`
	MAC       string    `json:"mac"`
	Rx        uint64    `json:"rx"`
	Tx        uint64    `json:"tx"`
	Connected int64     `json:"connected_s"` // -1 when the driver does not report it
	At        time.Time `json:"at"`
}

type rawKey struct{ iface, mac string }

// file is clients.json.
type file struct {
	SavedAt  time.Time `json:"saved_at"`
	OffsetS  *int      `json:"utc_offset_s,omitempty"` // the last UTC offset read from the router
	ClearDay int       `json:"clear_day,omitempty"`    // the last clear day read from the router
	Clients  []*entry  `json:"clients"`
	Stations []raw     `json:"stations"`
}

// Iface is a Wi-Fi interface of the router.
type Iface struct {
	Name  string
	Band  string // 2.4g, 5g, 6g
	Guest bool
}

type presence struct {
	iface          Iface
	downBps, upBps uint64
}

// Tracker keeps the counters. Set the exported fields, then Load, then Run.
type Tracker struct {
	Runner  Runner
	Path    string // /data/backpocket/clients.json
	ARPPath string // /proc/net/arp
	SysNet  string // /sys/class/net: interfaces missing there are not asked; "" asks all
	Now     func() time.Time
	Log     *log.Logger

	mu       sync.Mutex
	entries  map[string]*entry
	last     map[rawKey]raw // in-process readings
	saved    map[rawKey]raw // readings from the file, used once per key
	savedAt  time.Time      // when the loaded file was written; zero without one
	started  time.Time      // first poll of this process
	online   map[string]presence
	ifaces   []Iface
	names    map[string]string
	offset   time.Duration // router local time minus UTC
	clearday int           // 1 … 31
	// Whether offset and clearday came from the router (now or before a
	// restart). Until then days and periods do not roll over: a guessed
	// value would zero every counter.
	offsetKnown, cleardayKnown bool
	lastSave                   time.Time

	// owned by the poll goroutine; a read that failed is tried again at the next poll
	ifacesAt, namesAt, offsetAt, cleardayAt time.Time
}

// Load reads the file. A missing file starts empty; an unreadable one is
// moved aside and the tracker starts empty (counting must never stop the
// daemon).
func (t *Tracker) Load() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.entries, t.last, t.saved, t.online = map[string]*entry{}, map[rawKey]raw{}, map[rawKey]raw{}, map[string]presence{}
	t.names, t.clearday = map[string]string{}, 1
	b, err := os.ReadFile(t.Path)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	var f file
	if err == nil {
		err = json.Unmarshal(b, &f)
	}
	if err != nil {
		t.Log.Printf("clients: %s unreadable, starting empty: %v", t.Path, err)
		_ = os.Rename(t.Path, t.Path+".bad")
		return
	}
	for _, e := range f.Clients {
		if mac, ok := NormalizeMAC(e.MAC); ok {
			e.MAC = mac
			t.entries[mac] = e
		}
	}
	for _, r := range f.Stations {
		t.saved[rawKey{r.Iface, r.MAC}] = r
	}
	t.savedAt = f.SavedAt
	if f.OffsetS != nil {
		t.offset, t.offsetKnown = time.Duration(*f.OffsetS)*time.Second, true
	}
	if f.ClearDay >= 1 && f.ClearDay <= 31 {
		t.clearday, t.cleardayKnown = f.ClearDay, true
	}
}

// NormalizeMAC returns an Ethernet MAC in upper case with colons.
func NormalizeMAC(s string) (string, bool) {
	hw, err := net.ParseMAC(strings.TrimSpace(s))
	if err != nil || len(hw) != 6 {
		return "", false
	}
	return strings.ToUpper(hw.String()), true
}

// Run polls every Interval until stop is closed, then saves. A panic in a
// poll is logged and the loop goes on.
func (t *Tracker) Run(stop <-chan struct{}) {
	tick := time.NewTicker(Interval)
	defer tick.Stop()
	for {
		t.safePoll()
		select {
		case <-stop:
			if err := t.Save(); err != nil {
				t.Log.Printf("clients: save: %v", err)
			}
			return
		case <-tick.C:
		}
	}
}

func (t *Tracker) safePoll() {
	defer func() {
		if p := recover(); p != nil {
			t.Log.Printf("clients: poll panic: %v", p)
		}
	}()
	t.Poll()
}

// Poll reads the stations once and updates the counters. Commands run
// outside the lock; only one goroutine may call Poll.
func (t *Tracker) Poll() {
	now := t.Now()
	t.refresh(now)
	t.mu.Lock()
	ifaces := slices.Clone(t.ifaces)
	t.mu.Unlock()

	type dump struct {
		iface    Iface
		stations []station
		ok       bool
	}
	dumps := make([]dump, 0, len(ifaces))
	for _, ifc := range ifaces {
		if t.SysNet != "" {
			if _, err := os.Stat(filepath.Join(t.SysNet, ifc.Name)); err != nil {
				dumps = append(dumps, dump{iface: ifc}) // guest Wi-Fi off, or a Wi-Fi restart
				continue
			}
		}
		out, err := t.Runner.Run("iw", "dev", ifc.Name, "station", "dump")
		dumps = append(dumps, dump{iface: ifc, stations: parseStations(out), ok: err == nil})
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.started.IsZero() {
		t.started = now
	}
	day, period := t.keys(now)
	t.rollover(now, day, period)
	online := map[string]presence{}
	for _, d := range dumps {
		if !d.ok {
			continue // missing interface (guest Wi-Fi off, Wi-Fi restart): keep its readings
		}
		seen := map[string]bool{}
		for _, st := range d.stations {
			seen[st.mac] = true
			down, up, dt := t.delta(d.iface.Name, st, now)
			e := t.entry(st.mac, day, period)
			e.Today.Down += down
			e.Today.Up += up
			e.Month.Down += down
			e.Month.Up += up
			e.LastSeen = now
			p := online[st.mac]
			if p.iface.Name == "" {
				p.iface = d.iface
			}
			if dt > 0 {
				p.downBps += uint64(float64(down) / dt)
				p.upBps += uint64(float64(up) / dt)
			}
			online[st.mac] = p
		}
		for k := range t.last {
			if k.iface == d.iface.Name && !seen[k.mac] {
				delete(t.last, k)
			}
		}
	}
	t.online = online
	t.prune(now)
	if t.lastSave.IsZero() {
		t.lastSave = now
	}
	if now.Sub(t.lastSave) >= SaveEvery {
		if err := t.saveLocked(now); err != nil {
			t.Log.Printf("clients: save: %v", err)
		}
	}
}

// delta turns one reading into bytes since the previous one, and the seconds
// between them for the speed (0: no speed this time).
func (t *Tracker) delta(iface string, st station, now time.Time) (down, up uint64, dt float64) {
	k := rawKey{iface, st.mac}
	cur := raw{Iface: iface, MAC: st.mac, Rx: st.rx, Tx: st.tx, Connected: st.connected, At: now}
	prev, ok := t.last[k]
	t.last[k] = cur
	if ok {
		dt = now.Sub(prev.At).Seconds()
		if reassociated(prev, cur) {
			return cur.Tx, cur.Rx, dt
		}
		return cur.Tx - prev.Tx, cur.Rx - prev.Rx, dt
	}
	// First reading of this (interface, MAC) in this process.
	if s, ok := t.saved[k]; ok {
		delete(t.saved, k)
		if sameAssociation(s, cur) {
			return cur.Tx - s.Tx, cur.Rx - s.Rx, 0
		}
	}
	ref := t.started
	if !t.savedAt.IsZero() {
		ref = t.savedAt
	}
	if cur.Connected >= 0 && time.Duration(cur.Connected)*time.Second < now.Sub(ref)+firstSightSlack {
		return cur.Tx, cur.Rx, 0 // the association began after our records end: all of it is new
	}
	return 0, 0, 0 // connected before our records: the counters so far are not ours to count
}

func reassociated(prev, cur raw) bool {
	if cur.Rx < prev.Rx || cur.Tx < prev.Tx {
		return true
	}
	return cur.Connected >= 0 && prev.Connected >= 0 && cur.Connected < prev.Connected
}

// sameAssociation tells whether a reading saved before a restart belongs to
// the association seen now.
func sameAssociation(s, cur raw) bool {
	if cur.Rx < s.Rx || cur.Tx < s.Tx {
		return false
	}
	if cur.Connected < 0 || s.Connected < 0 {
		return true
	}
	elapsed := int64(cur.At.Sub(s.At) / time.Second)
	return elapsed >= 0 && cur.Connected+assocSlack >= s.Connected+elapsed
}

func (t *Tracker) entry(mac, day, period string) *entry {
	e := t.entries[mac]
	if e == nil {
		e = &entry{MAC: mac, Day: day, Period: period}
		t.entries[mac] = e
	}
	return e
}

// keys gives the local date (today) and the local date the current monthly
// period started.
func (t *Tracker) keys(now time.Time) (day, period string) {
	local := now.UTC().Add(t.offset)
	return local.Format(time.DateOnly), periodStart(local, t.clearday).Format(time.DateOnly)
}

// rollover zeroes Today on a new local day and Month on a new period. While
// the clock is unset nothing rolls over; nor do days before the UTC offset
// and periods before the clear day have been read from the router once.
func (t *Tracker) rollover(now time.Time, day, period string) {
	if now.Before(sane) {
		return
	}
	for _, e := range t.entries {
		if e.Day != day && t.offsetKnown {
			e.Day, e.Today = day, Amount{}
		}
		if e.Period != period && t.offsetKnown && t.cleardayKnown {
			e.Period, e.Month = period, Amount{}
		}
	}
}

// rekey moves the day and period keys to the current ones without zeroing:
// the keys of entries made before the router's offset and clear day were
// first known were guesses, and their counts belong to the current ones.
func (t *Tracker) rekey(now time.Time) {
	if now.Before(sane) {
		return
	}
	day, period := t.keys(now)
	for _, e := range t.entries {
		e.Day, e.Period = day, period
	}
}

// periodStart is the start (a date, at midnight) of the monthly period that
// contains the local date d, for a clear day cd; a clear day beyond the end
// of a month falls on its last day.
func periodStart(d time.Time, cd int) time.Time {
	y, m, day := d.Date()
	start := func(y int, m time.Month) time.Time {
		last := time.Date(y, m+1, 0, 0, 0, 0, 0, time.UTC).Day()
		return time.Date(y, m, min(max(cd, 1), last), 0, 0, 0, 0, time.UTC)
	}
	if s := start(y, m); day >= s.Day() {
		return s
	}
	return start(y, m-1)
}

// prune drops entries not seen nor touched for keepFor, then the oldest
// offline ones beyond maxEntries.
func (t *Tracker) prune(now time.Time) {
	touched := func(e *entry) time.Time {
		if e.Updated.After(e.LastSeen) {
			return e.Updated
		}
		return e.LastSeen
	}
	if now.Before(sane) {
		return
	}
	for mac, e := range t.entries {
		if now.Sub(touched(e)) > keepFor {
			delete(t.entries, mac)
		}
	}
	if len(t.entries) <= maxEntries {
		return
	}
	var offline []*entry
	for mac, e := range t.entries {
		if _, on := t.online[mac]; !on {
			offline = append(offline, e)
		}
	}
	slices.SortFunc(offline, func(a, b *entry) int { return touched(a).Compare(touched(b)) })
	for _, e := range offline[:min(len(offline), len(t.entries)-maxEntries)] {
		delete(t.entries, e.MAC)
	}
}

// Save writes the file now.
func (t *Tracker) Save() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.saveLocked(t.Now())
}

func (t *Tracker) saveLocked(now time.Time) error {
	f := file{SavedAt: now.UTC(), Clients: make([]*entry, 0, len(t.entries)), Stations: make([]raw, 0, len(t.last))}
	for _, e := range t.entries {
		f.Clients = append(f.Clients, e)
	}
	slices.SortFunc(f.Clients, func(a, b *entry) int { return cmp.Compare(a.MAC, b.MAC) })
	for _, r := range t.last {
		f.Stations = append(f.Stations, r)
	}
	if t.offsetKnown {
		secs := int(t.offset / time.Second)
		f.OffsetS = &secs
	}
	if t.cleardayKnown {
		f.ClearDay = t.clearday
	}
	slices.SortFunc(f.Stations, func(a, b raw) int { return cmp.Or(cmp.Compare(a.Iface, b.Iface), cmp.Compare(a.MAC, b.MAC)) })
	b, err := json.Marshal(f)
	if err != nil {
		return err
	}
	if err := atomicfile.Write(t.Path, append(b, '\n'), 0o600); err != nil {
		return err
	}
	t.lastSave = now
	return nil
}

// Clients lists the clients to show: online ones, those seen in the current
// period and those with a limit, by this period's usage (largest first).
func (t *Tracker) Clients() []View {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.rolloverNow()
	out := []View{}
	for mac, e := range t.entries {
		_, on := t.online[mac]
		if on || e.Limit != nil || !e.LastSeen.Before(t.periodInstant(e.Period)) {
			out = append(out, t.view(e))
		}
	}
	slices.SortFunc(out, func(a, b View) int {
		return cmp.Or(cmp.Compare(b.Month.Down+b.Month.Up, a.Month.Down+a.Month.Up), cmp.Compare(a.MAC, b.MAC))
	})
	return out
}

// Client returns one client's view, ErrNotFound if it has no record.
func (t *Tracker) Client(mac string) (View, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.rolloverNow()
	e := t.entries[mac]
	if e == nil {
		return View{}, ErrNotFound
	}
	return t.view(e), nil
}

// rolloverNow rolls the counters over to the current day and period, so a
// read between polls never shows yesterday's numbers.
func (t *Tracker) rolloverNow() {
	now := t.Now()
	day, period := t.keys(now)
	t.rollover(now, day, period)
}

func (t *Tracker) periodInstant(period string) time.Time {
	d, err := time.Parse(time.DateOnly, period)
	if err != nil {
		return time.Time{}
	}
	return d.Add(-t.offset)
}

func (t *Tracker) view(e *entry) View {
	since := t.periodInstant(e.Period)
	if e.ResetAt.After(since) {
		since = e.ResetAt
	}
	v := View{MAC: e.MAC, Name: t.names[e.MAC], Today: e.Today, Month: e.Month,
		CountingSince: since.UTC().Truncate(time.Second).Format(time.RFC3339)}
	if e.Limit != nil {
		l := *e.Limit
		v.Limit = &l
	}
	if p, ok := t.online[e.MAC]; ok {
		v.Online, v.Iface, v.Band, v.Guest = true, p.iface.Name, p.iface.Band, p.iface.Guest
		v.DownBps, v.UpBps = p.downBps, p.upBps
	}
	return v
}

// Reset zeroes a client's counters (today and this period) and saves at once.
// On a failed save nothing changes.
func (t *Tracker) Reset(mac string) (View, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	e := t.entries[mac]
	if e == nil {
		return View{}, ErrNotFound
	}
	now := t.Now()
	old := *e
	e.Today, e.Month, e.ResetAt, e.Updated = Amount{}, Amount{}, now.UTC(), now.UTC()
	if err := t.saveLocked(now); err != nil {
		*e = old
		return View{}, err
	}
	return t.view(e), nil
}

// SetLimit stores a client's limit (both 0 removes it) and saves at once. A
// MAC not seen yet gets a record, so the limit applies when it shows up. On a
// failed save nothing changes.
func (t *Tracker) SetLimit(mac string, l Limit) (View, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.rolloverNow()
	now := t.Now()
	e, existed := t.entries[mac]
	if !existed {
		day, period := t.keys(now)
		e = &entry{MAC: mac, Day: day, Period: period}
		t.entries[mac] = e
	}
	old := *e
	e.Limit, e.Updated = nil, now.UTC()
	if l.DownKbps != 0 || l.UpKbps != 0 {
		e.Limit = &l
	}
	if err := t.saveLocked(now); err != nil {
		*e = old
		if !existed {
			delete(t.entries, mac)
		}
		return View{}, err
	}
	return t.view(e), nil
}

// Limits returns the saved limits by MAC.
func (t *Tracker) Limits() map[string]Limit {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := map[string]Limit{}
	for mac, e := range t.entries {
		if e.Limit != nil {
			out[mac] = *e.Limit
		}
	}
	return out
}

// Ifaces returns the names of the router's Wi-Fi interfaces (some may not
// exist right now: guest Wi-Fi off, a Wi-Fi restart).
func (t *Tracker) Ifaces() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]string, 0, len(t.ifaces))
	for _, i := range t.ifaces {
		out = append(out, i.Name)
	}
	return out
}

// MACOf returns the MAC of a LAN neighbour by IP (the ARP table, then the
// IPv6 neighbours), "" when unknown.
func (t *Tracker) MACOf(ip string) string {
	addr := net.ParseIP(ip)
	if addr == nil {
		return ""
	}
	if addr.To4() != nil {
		b, err := os.ReadFile(t.ARPPath)
		if err != nil {
			return ""
		}
		for _, line := range strings.Split(string(b), "\n")[1:] {
			f := strings.Fields(line)
			if len(f) >= 4 && net.ParseIP(f[0]).Equal(addr) {
				if mac, ok := NormalizeMAC(f[3]); ok && mac != "00:00:00:00:00:00" {
					return mac
				}
			}
		}
		return ""
	}
	out, err := t.Runner.Run("ip", "-6", "neigh", "show")
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) == 0 || !net.ParseIP(f[0]).Equal(addr) {
			continue
		}
		if i := slices.Index(f, "lladdr"); i >= 0 && i+1 < len(f) {
			if mac, ok := NormalizeMAC(f[i+1]); ok {
				return mac
			}
		}
	}
	return ""
}

// refresh re-reads the interfaces and names every minute, the UTC offset and
// the clear day every hour. Failures keep the previous values; a failed
// offset or clear day read is tried again at the next poll.
func (t *Tracker) refresh(now time.Time) {
	if t.ifacesAt.IsZero() || now.Sub(t.ifacesAt) >= ifacesEvery {
		t.ifacesAt = now
		ifaces := defaultIfaces
		if out, err := t.Runner.Run("uci", "-q", "show", "wireless"); err == nil {
			if got := parseIfaces(out); len(got) > 0 {
				ifaces = got
			}
		}
		t.mu.Lock()
		t.ifaces = ifaces
		t.mu.Unlock()
	}
	if t.offsetAt.IsZero() || now.Sub(t.offsetAt) >= clockEvery {
		if off, ok := t.readOffset(); ok {
			t.offsetAt = now
			t.mu.Lock()
			first := !t.offsetKnown
			t.offset, t.offsetKnown = off, true
			if first {
				t.rekey(now)
			}
			t.mu.Unlock()
		}
	}
	if t.cleardayAt.IsZero() || now.Sub(t.cleardayAt) >= clockEvery {
		if cd, ok := t.readClearday(); ok {
			t.cleardayAt = now
			t.mu.Lock()
			first := !t.cleardayKnown
			t.clearday, t.cleardayKnown = cd, true
			if first {
				t.rekey(now)
			}
			t.mu.Unlock()
		}
	}
	if t.namesAt.IsZero() || now.Sub(t.namesAt) >= namesEvery {
		t.namesAt = now
		names := t.readNames()
		t.mu.Lock()
		for mac, n := range names {
			t.names[mac] = n
		}
		t.mu.Unlock()
	}
}

// defaultIfaces is the U60 Pro's layout, used when uci cannot be read.
var defaultIfaces = []Iface{{"wlan0", "2.4g", false}, {"wlan1", "2.4g", true}, {"wlan2", "5g", false}, {"wlan3", "5g", true}}

var ifaceLine = regexp.MustCompile(`^wireless\.(main|guest)_(2g|5g|6g)\.ifname='?([A-Za-z0-9_.-]+)'?$`)

func parseIfaces(out string) []Iface {
	var got []Iface
	for _, line := range strings.Split(out, "\n") {
		m := ifaceLine.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			continue
		}
		band := m[2]
		if band == "2g" {
			band = "2.4g"
		}
		got = append(got, Iface{Name: m[3], Band: band, Guest: m[1] == "guest"})
	}
	slices.SortFunc(got, func(a, b Iface) int { return cmp.Compare(a.Name, b.Name) })
	return got
}

func (t *Tracker) readOffset() (time.Duration, bool) {
	out, err := t.Runner.Run("date", "+%z")
	if err != nil {
		return 0, false
	}
	z, err := time.Parse("-0700", strings.TrimSpace(out))
	if err != nil {
		return 0, false
	}
	_, secs := z.Zone()
	return time.Duration(secs) * time.Second, true
}

func (t *Tracker) readClearday() (int, bool) {
	out, err := t.Runner.Run("ubus", "call", "zwrt_data", "get_wwandst_clearday", `{"source_module":"web","cid":1}`)
	if err != nil {
		return 0, false
	}
	var r struct {
		Enable   flexString `json:"enable"`
		Clearday flexString `json:"clearday"`
	}
	if json.Unmarshal([]byte(out), &r) != nil {
		return 0, false
	}
	if r.Enable != "1" {
		return 1, true
	}
	cd, err := strconv.Atoi(string(r.Clearday))
	if err != nil || cd < 1 || cd > 31 {
		return 1, true
	}
	return cd, true
}

// readNames asks the router for device names: the user-set ones first, then
// the DHCP host names of Wi-Fi and cable clients.
func (t *Tracker) readNames() map[string]string {
	names := map[string]string{}
	add := func(mac, name string, override bool) {
		m, ok := NormalizeMAC(mac)
		name = strings.TrimSpace(name)
		if !ok || name == "" || name == "*" {
			return
		}
		if _, has := names[m]; !has || override {
			names[m] = name
		}
	}
	type host struct {
		MAC      string `json:"mac_address"`
		Hostname string `json:"hostname"`
	}
	var wifi struct {
		List []host `json:"wireless_access_list_info"`
	}
	if out, err := t.Runner.Run("ubus", "call", "zwrt_router.api", "router_wireless_access_list", `{"start_id":1,"end_id":64}`); err == nil && json.Unmarshal([]byte(out), &wifi) == nil {
		for _, h := range wifi.List {
			add(h.MAC, h.Hostname, false)
		}
	}
	var lan struct {
		List []host `json:"lan_access_list_info"`
	}
	if out, err := t.Runner.Run("ubus", "call", "zwrt_router.api", "router_lan_access_list", "{}"); err == nil && json.Unmarshal([]byte(out), &lan) == nil {
		for _, h := range lan.List {
			add(h.MAC, h.Hostname, false)
		}
	}
	var mod struct {
		Devices []struct {
			MAC      string `json:"mac"`
			Hostname string `json:"hostname"`
		} `json:"devices"`
	}
	if out, err := t.Runner.Run("ubus", "call", "zwrt_router.api", "router_get_modified_lan_hostname", "{}"); err == nil && json.Unmarshal([]byte(out), &mod) == nil {
		for _, d := range mod.Devices {
			add(d.MAC, d.Hostname, true)
		}
	}
	return names
}

// flexString accepts a JSON string or number (ubus replies use both).
type flexString string

func (f *flexString) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		*f = flexString(s)
		return nil
	}
	var n json.Number
	if err := json.Unmarshal(b, &n); err != nil {
		return fmt.Errorf("not a string or number: %s", b)
	}
	*f = flexString(n.String())
	return nil
}

// station is one entry of `iw dev X station dump`.
type station struct {
	mac       string
	rx, tx    uint64
	connected int64 // seconds, -1 when absent
}

func parseStations(out string) []station {
	var list []station
	var cur *station
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(line, "Station "); ok {
			f := strings.Fields(rest)
			cur = nil
			if len(f) > 0 {
				if mac, ok := NormalizeMAC(f[0]); ok {
					list = append(list, station{mac: mac, connected: -1})
					cur = &list[len(list)-1]
				}
			}
			continue
		}
		if cur == nil {
			continue
		}
		key, val, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		f := strings.Fields(val)
		if len(f) == 0 {
			continue
		}
		n, err := strconv.ParseUint(f[0], 10, 64)
		if err != nil {
			continue
		}
		switch strings.TrimSpace(key) {
		case "rx bytes":
			cur.rx = n
		case "tx bytes":
			cur.tx = n
		case "connected time":
			cur.connected = int64(n)
		}
	}
	return list
}
