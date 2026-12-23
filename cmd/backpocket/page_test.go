package main

import (
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	a := ln.Addr().String()
	_ = ln.Close()
	return a
}

// get asks the page at addr with that Host header; "" when nothing listens.
func get(addr string) string {
	c := &http.Client{Timeout: time.Second}
	resp, err := c.Get("http://" + addr + "/")
	if err != nil {
		return ""
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

// Review finding 4: the page binds in the background on the LAN's current
// address and follows it, so a changed LAN subnet never keeps the daemon
// from starting.
func TestPageBindsInTheBackgroundAndFollowsTheLAN(t *testing.T) {
	var want atomic.Value
	want.Store("")
	p := &pageServer{want: func() string { return want.Load().(string) }, every: 20 * time.Millisecond, retry: 20 * time.Millisecond,
		log: log.New(io.Discard, "", 0)}
	p.srv = &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !p.hostOK(r.Host) {
			w.WriteHeader(http.StatusMisdirectedRequest)
			return
		}
		_, _ = io.WriteString(w, "page")
	})}
	stop, bound, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() { p.run(stop, bound); close(done) }()

	select { // no address yet: nothing listens, and nothing waits for it
	case <-bound:
		t.Fatal("bound without an address")
	case <-time.After(100 * time.Millisecond):
	}
	a := freeAddr(t)
	want.Store(a)
	select {
	case <-bound:
	case <-time.After(5 * time.Second):
		t.Fatal("never bound")
	}
	if got := get(a); got != "page" || p.hostOK("192.168.0.1:9191") {
		t.Fatalf("on %s: %q", a, got)
	}

	b := freeAddr(t) // the owner changed the LAN
	want.Store(b)
	for i := 0; get(b) != "page"; i++ {
		if i == 250 {
			t.Fatalf("never moved to %s", b)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if get(a) != "" || p.hostOK(a) || !p.hostOK(b) {
		t.Errorf("the old address still answers or is still accepted")
	}

	close(stop)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := p.srv.Shutdown(ctx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("run did not end")
	}
}

type ipOutput struct {
	out string
	err error
}

func (o ipOutput) Run(string, ...string) (string, error) { return o.out, o.err }

func TestLanAddr(t *testing.T) {
	for _, c := range []struct {
		out  string
		err  error
		want string
	}{
		{"6: br-lan    inet 192.168.8.1/24 brd 192.168.8.255 scope global br-lan\\       valid_lft forever preferred_lft forever", nil, "192.168.8.1:9191"},
		{"6: br-lan    inet 192.168.0.1/24 brd 192.168.0.255 scope global br-lan", nil, "192.168.0.1:9191"},
		{"", nil, ""},
		{`Device "br-lan" does not exist.`, errors.New("exit status 1"), ""},
	} {
		if got := lanAddr(ipOutput{c.out, c.err}); got != c.want {
			t.Errorf("%q: %q, want %q", c.out, got, c.want)
		}
	}
}
