package main

import (
	"errors"
	"log"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// pagePort is where the page and the API listen, on the LAN's address.
const pagePort = "9191"

// pageServer keeps the page and the API on the LAN's current address (by
// default br-lan's IPv4 address, port 9191), never only on a fixed one: the
// owner may change the LAN's subnet in the stock web, and then 192.168.0.1
// would never bind again. It binds in the background, so nothing else waits
// for it, retries every few seconds while that fails, and moves when the
// address changes.
type pageServer struct {
	srv   *http.Server
	want  func() string // where to listen now; "" while unknown
	every time.Duration // how often a bound address is checked against want
	retry time.Duration // how long to wait after a failed bind
	log   *log.Logger

	addr atomic.Value // string: the address served now
}

// hostOK is the Host check: only the address served now (DNS rebinding guard).
func (p *pageServer) hostOK(host string) bool {
	a, _ := p.addr.Load().(string)
	return a != "" && host == a
}

// run serves until stop is closed and the server shut down. bound is closed
// the first time the page listens.
func (p *pageServer) run(stop <-chan struct{}, bound chan<- struct{}) {
	var once sync.Once
	failed := ""
	for {
		want := p.want()
		var ln net.Listener
		err := errors.New("the LAN has no IPv4 address yet")
		if want != "" {
			ln, err = net.Listen("tcp", want)
		}
		if err != nil {
			if msg := want + err.Error(); msg != failed {
				failed = msg
				p.log.Printf("page: cannot listen on %q yet (%v), trying again in the background", want, err)
			}
			select {
			case <-stop:
				return
			case <-time.After(p.retry):
			}
			continue
		}
		failed = ""
		p.addr.Store(ln.Addr().String())
		once.Do(func() { close(bound) })
		p.log.Printf("serving http://%s", ln.Addr())
		served := make(chan error, 1)
		go func() { served <- p.srv.Serve(ln) }()
		for moved := false; !moved; {
			select {
			case err := <-served:
				if errors.Is(err, http.ErrServerClosed) {
					return
				}
				p.log.Printf("page: %v, listening again", err)
				moved = true
			case <-stop:
				return // the shutdown closes the listener
			case <-time.After(p.every):
				if now := p.want(); now != "" && now != want {
					p.log.Printf("page: the LAN address is %s now, moving there", now)
					_ = ln.Close()
					if err := <-served; err != nil && !errors.Is(err, net.ErrClosed) {
						p.log.Printf("page: %v", err)
					}
					moved = true
				}
			}
		}
	}
}

// lanAddr returns br-lan's IPv4 address with the page's port, "" while it
// has none.
func lanAddr(r interface {
	Run(name string, args ...string) (string, error)
}) string {
	out, err := r.Run("ip", "-o", "-4", "addr", "show", "dev", "br-lan", "scope", "global")
	if err != nil {
		return ""
	}
	fields := strings.Fields(out)
	for i := 0; i+1 < len(fields); i++ {
		if fields[i] != "inet" {
			continue
		}
		if p, err := netip.ParsePrefix(fields[i+1]); err == nil && p.Addr().Is4() {
			return net.JoinHostPort(p.Addr().String(), pagePort)
		}
	}
	return ""
}
