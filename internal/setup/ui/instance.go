package ui

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/devXpro/backpocket/internal/setup/flow"
)

// instanceFile holds the running instance's page address (with its token),
// readable only by this user.
const instanceFile = "instance.url"

// releaseWait bounds the wait for a running instance that agreed to quit to
// give up its claim.
const releaseWait = 5 * time.Second

// Handover decides what a new launch does about a Setup that already runs
// for this user. A non-empty page means: open that page and exit. An empty
// page means: start normally. A non-empty note is one line for stderr.
//
// Only an instance of the same Setup and payload version gets the launch.
// Another version that is idle is asked to quit; one that is working on the
// router is left alone and gets the launch, with a note.
func Handover(dir, setup, backpocket string) (page, note string) {
	page, ok := Running(dir)
	if !ok {
		return "", ""
	}
	st, err := peek(page)
	if err != nil {
		return page, "" // it is a Setup, but it doesn't say which: as before
	}
	if st.Setup == setup && st.Version == backpocket {
		return page, ""
	}
	busy := fmt.Sprintf("Another Backpocket Setup (%s) is still working on the router; finish there, then run this one again.", st.Setup)
	if working(st) {
		return page, busy
	}
	switch err := askQuit(page); {
	case errors.Is(err, errWorking):
		return page, busy
	case err != nil:
		// Older than the quit request: it stays until its tab is closed.
		return "", fmt.Sprintf("Another Backpocket Setup (%s) is still open in a browser tab; close that tab.", st.Setup)
	}
	if !released(dir, page, releaseWait) {
		return "", fmt.Sprintf("Another Backpocket Setup (%s) is still closing.", st.Setup)
	}
	return "", ""
}

// working reports whether a Setup is in the middle of a change on the
// router: USB debugging on or files moving (Busy), or an operation's step
// still running, such as the wait for the router after its restart.
func working(st flow.State) bool {
	if st.Busy {
		return true
	}
	for _, s := range st.Steps {
		if s.State == "active" {
			return true
		}
	}
	return false
}

// peek reads a running instance's current state: the first event of its
// stream, which every Setup version sends.
func peek(page string) (flow.State, error) {
	u, err := url.Parse(page)
	if err != nil {
		return flow.State{}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	events := u.Scheme + "://" + u.Host + "/api/events?t=" + url.QueryEscape(u.Query().Get("t"))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, events, nil)
	if err != nil {
		return flow.State{}, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return flow.State{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return flow.State{}, fmt.Errorf("events: %s", resp.Status)
	}
	r := bufio.NewReader(io.LimitReader(resp.Body, 1<<20))
	for {
		line, err := r.ReadString('\n')
		if data, ok := strings.CutPrefix(line, "data: "); ok {
			var st flow.State
			return st, json.Unmarshal([]byte(data), &st)
		}
		if err != nil {
			return flow.State{}, err
		}
	}
}

// errWorking is a running instance's refusal to quit mid-change.
var errWorking = errors.New("setup is working on the router")

// askQuit asks a running instance to quit, with its token.
func askQuit(page string) error {
	u, err := url.Parse(page)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.Scheme+"://"+u.Host+"/api/quit", strings.NewReader("{}"))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Setup-Token", u.Query().Get("t"))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusNoContent:
		return nil
	case http.StatusConflict:
		return errWorking
	}
	return fmt.Errorf("quit: %s", resp.Status)
}

// released waits until the instance file no longer holds page.
func released(dir, page string, wait time.Duration) bool {
	deadline := time.Now().Add(wait)
	for {
		b, err := os.ReadFile(filepath.Join(dir, instanceFile))
		if err != nil || strings.TrimSpace(string(b)) != page {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(100 * time.Millisecond)
	}
}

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
