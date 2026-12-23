// Package bpapi reads Backpocket's own API on the router (port 9191): whether
// it answers, whether the build is old (no /api/v1/system), and the version.
package bpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"strings"
	"time"
)

// Presence is what answers on :9191 before anyone signs in.
type Presence int

const (
	// Absent: nothing answers (not installed, or stopped after a firmware update).
	Absent Presence = iota
	// Legacy: an old build without /api/v1/system and without updates over the air.
	Legacy
	// Current: a build with /api/v1/system (it asks for a login).
	Current
)

func (p Presence) String() string {
	return [...]string{"absent", "legacy", "current"}[p]
}

// Client is one router's Backpocket API, e.g. "http://192.168.0.1:9191".
type Client struct {
	Base string
	HTTP *http.Client
}

// New returns a client with short timeouts and a cookie jar for the session.
func New(base string) *Client {
	jar, _ := cookiejar.New(nil)
	return &Client{Base: strings.TrimRight(base, "/"), HTTP: &http.Client{Timeout: 5 * time.Second, Jar: jar}}
}

// Probe tells which kind of Backpocket answers. Only anonymous reads.
func (c *Client) Probe(ctx context.Context) Presence {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.Base+"/api/v1/system", nil)
	if err != nil {
		return Absent
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return Absent
	}
	defer func() { _ = resp.Body.Close() }()
	var body struct {
		Code string `json:"code"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&body)
	switch {
	case resp.StatusCode == http.StatusNotFound && body.Code == "not_found":
		return Legacy
	case resp.StatusCode == http.StatusOK, resp.StatusCode == http.StatusUnauthorized,
		resp.StatusCode == http.StatusMisdirectedRequest:
		return Current
	}
	return Absent
}

// ErrWrongPassword and ErrLocked come from Backpocket's login, which checks
// the password with the router's own login.
var (
	ErrWrongPassword = errors.New("wrong password")
	ErrLocked        = errors.New("login locked")
)

// System is the part of GET /api/v1/system the installer reads.
type System struct {
	Version string `json:"version"`
	Commit  string `json:"commit"`
}

// Version signs in with the admin password and reads /api/v1/system. The
// password goes out once, only in the request body.
func (c *Client) Version(ctx context.Context, password string) (System, error) {
	body, _ := json.Marshal(map[string]string{"password": password})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Base+"/api/v1/login", bytes.NewReader(body))
	if err != nil {
		return System{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Backpocket", "1")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return System{}, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized:
		return System{}, ErrWrongPassword
	case http.StatusTooManyRequests:
		return System{}, ErrLocked
	default:
		return System{}, fmt.Errorf("login: HTTP %d", resp.StatusCode)
	}
	req, err = http.NewRequestWithContext(ctx, http.MethodGet, c.Base+"/api/v1/system", nil)
	if err != nil {
		return System{}, err
	}
	resp, err = c.HTTP.Do(req)
	if err != nil {
		return System{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return System{}, fmt.Errorf("system: HTTP %d", resp.StatusCode)
	}
	var sys System
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&sys); err != nil {
		return System{}, fmt.Errorf("system: %w", err)
	}
	return sys, nil
}
