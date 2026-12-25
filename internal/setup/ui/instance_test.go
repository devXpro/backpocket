package ui

import (
	"bufio"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devXpro/backpocket/internal/setup/flow"
)

// fakeInstance is a running Setup of some version: its ping, its event
// stream and (unless quit is 0, an older Setup) its quit request.
type fakeInstance struct {
	state flow.State
	quit  int // the quit request's answer; 0: no such endpoint
	asked atomic.Int32
}

func (f *fakeInstance) start(t *testing.T, dir string) string {
	t.Helper()
	const token = "tok"
	var release func()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/ping":
			if r.URL.Query().Get("t") == token {
				_, _ = w.Write([]byte("backpocket-setup"))
				return
			}
		case "GET /api/events":
			if r.URL.Query().Get("t") == token {
				b, _ := json.Marshal(f.state)
				_, _ = w.Write([]byte("data: " + string(b) + "\n\n"))
				w.(http.Flusher).Flush()
				<-r.Context().Done()
				return
			}
		case "POST /api/quit":
			if f.quit == 0 {
				http.NotFound(w, r)
				return
			}
			if r.Header.Get("X-Setup-Token") == token && r.Header.Get("Content-Type") == "application/json" {
				f.asked.Add(1)
				if f.quit == http.StatusNoContent {
					// Quitting takes a moment before the claim goes.
					time.AfterFunc(200*time.Millisecond, release)
				}
				w.WriteHeader(f.quit)
				return
			}
		}
		http.Error(w, "forbidden", http.StatusForbidden)
	}))
	t.Cleanup(ts.Close)
	page := ts.URL + "/?t=" + token
	var err error
	if release, err = Claim(dir, page); err != nil {
		t.Fatal(err)
	}
	return page
}

func TestHandover(t *testing.T) {
	const mine = "1.0.1"
	idle := flow.State{Screen: "home", Setup: "1.0.0", Version: "1.0.0"}
	busy := idle
	busy.Screen, busy.Busy = "install", true
	restarting := idle
	restarting.Screen = "install"
	restarting.Steps = []flow.Step{{ID: "restart", State: "done"}, {ID: "online", State: "active"}}
	samePage := flow.State{Screen: "home", Setup: mine, Version: mine}

	for _, tc := range []struct {
		name      string
		running   flow.State
		quit      int
		handOver  bool // the launch opens the running instance's page
		note      bool
		askedQuit int32
	}{
		{"same version", samePage, http.StatusNoContent, true, false, 0},
		{"other version, idle", idle, http.StatusNoContent, false, false, 1},
		{"other version, busy", busy, http.StatusNoContent, true, true, 0},
		{"other version, waiting for the restart", restarting, http.StatusNoContent, true, true, 0},
		{"other version, busy by the time it is asked", idle, http.StatusConflict, true, true, 1},
		{"other version without the quit request", idle, 0, false, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			f := &fakeInstance{state: tc.running, quit: tc.quit}
			running := f.start(t, dir)
			page, note := Handover(dir, mine, mine)
			want := ""
			if tc.handOver {
				want = running
			}
			if page != want {
				t.Fatalf("page %q, want %q", page, want)
			}
			if (note != "") != tc.note {
				t.Fatalf("note %q", note)
			}
			if got := f.asked.Load(); got != tc.askedQuit {
				t.Fatalf("quit asked %d times, want %d", got, tc.askedQuit)
			}
			if tc.quit == http.StatusNoContent && tc.askedQuit == 1 {
				if _, ok := Running(dir); ok {
					t.Fatal("started before the old instance released its claim")
				}
			}
		})
	}
}

func TestHandoverNoInstance(t *testing.T) {
	if page, note := Handover(t.TempDir(), "1.0.1", "1.0.1"); page != "" || note != "" {
		t.Fatalf("page %q note %q", page, note)
	}
}

// TestQuitRequest asks a real idle instance of another version to quit: the
// request needs the token and JSON, and the open tab gets "bye".
func TestQuitRequest(t *testing.T) {
	s, ts := newServer(t)
	for _, h := range []map[string]string{
		{"Content-Type": "application/json"},
		{"X-Setup-Token": s.Token()},
	} {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/quit", strings.NewReader("{}"))
		for k, v := range h {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil || resp.StatusCode < 400 {
			t.Fatalf("quit with %v: %v %v", h, resp, err)
		}
	}

	resp, err := http.Get(ts.URL + "/api/events?t=" + s.Token())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	tab := bufio.NewReader(resp.Body)
	if line, _ := tab.ReadString('\n'); !strings.HasPrefix(line, "data: ") {
		t.Fatalf("first event %q", line)
	}

	dir := t.TempDir()
	release, err := Claim(dir, ts.URL+"/?t="+s.Token())
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		<-s.Quit()
		release()
	}()
	if page, note := Handover(dir, "1.0.1", "1.0.1"); page != "" || note != "" {
		t.Fatalf("page %q note %q", page, note)
	}
	for {
		line, err := tab.ReadString('\n')
		if err != nil {
			t.Fatalf("no bye: %v", err)
		}
		if line == "event: bye\n" {
			break
		}
	}
}
