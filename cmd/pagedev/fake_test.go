package main

import (
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The harness keeps the real API's rules and the page's rules for the own device.
func TestFakeAPI(t *testing.T) {
	page := filepath.Join(t.TempDir(), "index.html")
	if err := os.WriteFile(page, []byte("<html></html>"), 0o600); err != nil {
		t.Fatal(err)
	}
	f := newFake("demo", false, time.Now)
	if err := f.setUpdate("available", -1); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(f.handler(page, log.New(io.Discard, "", 0)))
	defer srv.Close()
	var cookie string
	call := func(method, path, body string, header bool) (int, map[string]any) {
		t.Helper()
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		if header {
			req.Header.Set("X-Backpocket", "1")
		}
		if cookie != "" {
			req.Header.Set("Cookie", cookie)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		if c := resp.Header.Get("Set-Cookie"); c != "" {
			cookie, _, _ = strings.Cut(c, ";")
		}
		v := map[string]any{}
		_ = json.NewDecoder(resp.Body).Decode(&v)
		return resp.StatusCode, v
	}
	if c, _ := call("GET", "/api/v1/status", "", false); c != http.StatusUnauthorized {
		t.Errorf("status without a session: %d", c)
	}
	if c, _ := call("POST", "/api/v1/login", `{"password":"demo"}`, false); c != http.StatusForbidden {
		t.Errorf("login without the header: %d", c)
	}
	if c, _ := call("POST", "/api/v1/login", `{"password":"demo"}`, true); c != http.StatusOK || cookie == "" {
		t.Fatalf("login: %d", c)
	}
	if c, v := call("GET", "/api/v1/status", "", false); c != http.StatusOK || v["state"] != "connected" {
		t.Errorf("status: %d %v", c, v)
	}
	if c, v := call("GET", "/api/v1/clients", "", false); c != http.StatusOK || len(v["clients"].([]any)) != 8 || v["clients"].([]any)[0].(map[string]any)["self"] != true {
		t.Errorf("clients: %d", c)
	}
	if c, v := call("POST", "/api/v1/clients/limit", `{"mac":"`+f.ownMAC+`","down_kbps":100,"up_kbps":0}`, true); c != http.StatusBadRequest || v["min_kbps"] != 500.0 {
		t.Errorf("own device under 500: %d %v", c, v)
	}
	if c, v := call("GET", "/api/v1/system", "", false); c != http.StatusOK || v["update"].(map[string]any)["state"] != "available" {
		t.Errorf("system: %d %v", c, v)
	}
	if c, _ := call("GET", "/dev/update?state=needs_setup", "", false); c != http.StatusOK {
		t.Errorf("dev update: %d", c)
	}
	if c, v := call("POST", "/api/v1/system/update/install", `{}`, true); c != http.StatusConflict || v["code"] != "needs_setup" {
		t.Errorf("install needs_setup: %d %v", c, v)
	}
}
