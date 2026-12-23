package ui

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// instanceFile holds the running instance's page address (with its token),
// readable only by this user.
const instanceFile = "instance.url"

// Running returns the page address of a Setup that is already running for
// this user, if one answers.
func Running(dir string) (string, bool) {
	b, err := os.ReadFile(filepath.Join(dir, instanceFile))
	if err != nil {
		return "", false
	}
	page := strings.TrimSpace(string(b))
	u, err := url.Parse(page)
	if err != nil || u.Hostname() != "127.0.0.1" {
		return "", false
	}
	ping := u.Scheme + "://" + u.Host + "/api/ping?t=" + url.QueryEscape(u.Query().Get("t"))
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ping, nil)
	if err != nil {
		return "", false
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", false
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64))
	if resp.StatusCode != http.StatusOK || string(body) != "backpocket-setup" {
		return "", false
	}
	return page, true
}

// Claim records this instance's page address; release removes it again.
func Claim(dir, page string) (release func(), err error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, instanceFile)
	if err := os.WriteFile(path, []byte(page+"\n"), 0o600); err != nil {
		return nil, err
	}
	return func() {
		if b, err := os.ReadFile(path); err == nil && strings.TrimSpace(string(b)) == page {
			_ = os.Remove(path)
		}
	}, nil
}
