package ui

import (
	"bufio"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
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

// Every key the page uses exists in English and Russian, and both
// catalogs have the same keys. The UI never says "root".
func TestCatalogs(t *testing.T) {
	load := func(name string) map[string]string {
		b, err := fs.ReadFile(webFS, "web/i18n/"+name)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]string
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return m
	}
	en, ru := load("en.json"), load("ru.json")
	for k := range en {
		if _, ok := ru[k]; !ok {
			t.Errorf("ru.json misses %s", k)
		}
	}
	for k := range ru {
		if _, ok := en[k]; !ok {
			t.Errorf("en.json misses %s", k)
		}
	}
	js, _ := fs.ReadFile(webFS, "web/app.js")
	used := regexp.MustCompile(`T\('([a-z_.]+[a-z_])'`).FindAllStringSubmatch(string(js), -1)
	for _, f := range []string{"engine.go", "home.go", "connect.go", "ops.go", "diag.go"} {
		src, err := os.ReadFile("../flow/" + f)
		if err != nil {
			t.Fatal(err)
		}
		used = append(used, regexp.MustCompile(`"(err\.[a-z_]+)"`).FindAllStringSubmatch(string(src), -1)...)
	}
	for _, m := range used {
		if _, ok := en[m[1]]; !ok {
			t.Errorf("%s is used but missing from en.json", m[1])
		}
	}
	bad := regexp.MustCompile(`(?i)\broot\b|jailbreak|рут\b|джейлбрейк`)
	for name, m := range map[string]map[string]string{"en": en, "ru": ru} {
		for k, v := range m {
			if bad.MatchString(v) {
				t.Errorf("%s %s says %q", name, k, v)
			}
		}
	}
}
