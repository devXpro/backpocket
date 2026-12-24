package ui

import (
	"bufio"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/devXpro/backpocket/internal/setup/flow"
)

func newServer(t *testing.T) (*Server, *httptest.Server) {
	t.Helper()
	e := flow.New(flow.Config{Targets: func() []flow.Target { return nil }})
	s := &Server{Engine: e}
	ln, err := s.Listen()
	if err != nil {
		t.Fatal(err)
	}
	_ = ln.Close()
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	s.addr = strings.TrimPrefix(ts.URL, "http://")
	return s, ts
}

func TestHostAndToken(t *testing.T) {
	s, ts := newServer(t)
	resp, err := http.Get(ts.URL + "/api/ping?t=" + s.Token())
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("ping: %v %v", resp, err)
	}
	resp, _ = http.Get(ts.URL + "/api/ping?t=wrong")
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("wrong token: %d", resp.StatusCode)
	}
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/ping?t="+s.Token(), nil)
	req.Host = "evil.example:80"
	resp, _ = http.DefaultClient.Do(req)
	if resp.StatusCode != http.StatusMisdirectedRequest {
		t.Fatalf("foreign host: %d", resp.StatusCode)
	}
	req, _ = http.NewRequest(http.MethodPost, ts.URL+"/api/answer", strings.NewReader(`{"seq":0,"action":"x"}`))
	req.Header.Set("Content-Type", "application/json")
	resp, _ = http.DefaultClient.Do(req)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("answer without token: %d", resp.StatusCode)
	}
	resp, _ = http.Get(ts.URL + "/")
	if resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get("Content-Security-Policy"), "default-src 'self'") {
		t.Fatalf("page: %d %v", resp.StatusCode, resp.Header)
	}
}

func TestEventsStreamState(t *testing.T) {
	s, ts := newServer(t)
	resp, err := http.Get(ts.URL + "/api/events?t=" + s.Token())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	line, err := bufio.NewReader(resp.Body).ReadString('\n')
	if err != nil || !strings.HasPrefix(line, "data: ") {
		t.Fatalf("first event %q %v", line, err)
	}
	var st flow.State
	if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &st); err != nil || st.Screen != "searching" {
		t.Fatalf("state %+v %v", st, err)
	}
}
