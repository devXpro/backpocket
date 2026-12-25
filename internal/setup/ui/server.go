// Package ui serves Backpocket Setup's page on 127.0.0.1 at a random port,
// behind a random token, and keeps the program alive while the page is open
// (or while the router is in the middle of a change).
package ui

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/devXpro/backpocket/internal/setup/flow"
)

//go:embed web
var webFS embed.FS

// Server is the page and its API.
type Server struct {
	Engine *flow.Engine
	// Grace is how long the program waits after the last page went away
	// (closed tab) before it quits; FirstWait is how long it waits for the
	// first page at all.
	Grace     time.Duration
	FirstWait time.Duration

	token string
	addr  string
	srv   *http.Server

	mu       sync.Mutex
	clients  int
	seen     bool
	lastGone time.Time
	quit     chan struct{}
	once     sync.Once
}

// Listen binds 127.0.0.1 on a random port.
func (s *Server) Listen() (net.Listener, error) {
	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		return nil, err
	}
	s.token = hex.EncodeToString(raw)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	s.addr = ln.Addr().String()
	s.quit = make(chan struct{})
	return ln, nil
}

// URL is the page's address with the token.
func (s *Server) URL() string { return "http://" + s.addr + "/?t=" + s.token }

// Token is the session token (for the single-instance file).
func (s *Server) Token() string { return s.token }

// Quit is closed when the program should end.
func (s *Server) Quit() <-chan struct{} { return s.quit }

// Serve runs until ctx ends or the page is gone for good.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	if s.Grace == 0 {
		s.Grace = 20 * time.Second
	}
	if s.FirstWait == 0 {
		s.FirstWait = 10 * time.Minute
	}
	s.srv = &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go s.watch(ctx)
	go func() {
		select {
		case <-ctx.Done():
		case <-s.quit:
		}
		sctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = s.srv.Shutdown(sctx)
	}()
	err := s.srv.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// watch ends the program when no page has been connected for Grace (or
// none ever came within FirstWait), unless the router is mid-change.
func (s *Server) watch(ctx context.Context) {
	start := time.Now()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		s.mu.Lock()
		clients, seen, gone := s.clients, s.seen, s.lastGone
		s.mu.Unlock()
		if clients > 0 || (s.Engine != nil && s.Engine.Busy()) {
			continue
		}
		if (seen && time.Since(gone) > s.Grace) || (!seen && time.Since(start) > s.FirstWait) {
			s.stop()
			return
		}
	}
}

func (s *Server) stop() { s.once.Do(func() { close(s.quit) }) }

// Handler is the HTTP handler: the Host check, the token, the routes.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	web, _ := fs.Sub(webFS, "web")
	static := http.FileServerFS(web)
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		b, _ := fs.ReadFile(web, "index.html")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(b)
	})
	mux.Handle("GET /assets/", http.StripPrefix("/assets/", static))
	mux.HandleFunc("GET /api/ping", func(w http.ResponseWriter, r *http.Request) {
		if !s.tokenOK(r.URL.Query().Get("t")) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		_, _ = io.WriteString(w, "backpocket-setup")
	})
	mux.HandleFunc("GET /api/events", s.events)
	mux.HandleFunc("POST /api/answer", s.answer)
	mux.HandleFunc("POST /api/quit", s.quitNow)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Only our own address: a web page elsewhere can't reach us by a
		// DNS name that points at 127.0.0.1.
		if r.Host != s.addr {
			http.Error(w, "unknown host", http.StatusMisdirectedRequest)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		// connect-src allows plain http too: the page checks that this browser
		// can reach Backpocket on the router (macOS Local Network permission).
		w.Header().Set("Content-Security-Policy",
			"default-src 'self'; img-src 'self' data:; style-src 'self'; script-src 'self'; connect-src 'self' http:; frame-ancestors 'none'")
		mux.ServeHTTP(w, r)
	})
}

func (s *Server) tokenOK(t string) bool {
	return s.token != "" && subtle.ConstantTimeCompare([]byte(t), []byte(s.token)) == 1
}

// events streams the engine's state (server-sent events). An open stream is
// also the page's heartbeat.
func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	if !s.tokenOK(r.URL.Query().Get("t")) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "no streaming", http.StatusInternalServerError)
		return
	}
	s.mu.Lock()
	s.clients++
	s.seen = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.clients--
		s.lastGone = time.Now()
		s.mu.Unlock()
	}()
	w.Header().Set("Content-Type", "text/event-stream")
	states, stop := s.Engine.Subscribe()
	defer stop()
	ping := time.NewTicker(15 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.quit:
			_, _ = io.WriteString(w, "event: bye\ndata: {}\n\n")
			flusher.Flush()
			return
		case <-ping.C:
			_, _ = io.WriteString(w, ": ping\n\n")
		case st := <-states:
			b, _ := json.Marshal(st)
			_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
		}
		flusher.Flush()
	}
}

// quitNow ends this instance for a newer launch of another version, unless
// the router is mid-change. Open tabs get "bye" and say Setup was closed.
func (s *Server) quitNow(w http.ResponseWriter, r *http.Request) {
	if !s.tokenOK(r.Header.Get("X-Setup-Token")) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		http.Error(w, "json only", http.StatusUnsupportedMediaType)
		return
	}
	if working(s.Engine.State()) {
		http.Error(w, "working on the router", http.StatusConflict)
		return
	}
	s.stop()
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) answer(w http.ResponseWriter, r *http.Request) {
	if !s.tokenOK(r.Header.Get("X-Setup-Token")) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		http.Error(w, "json only", http.StatusUnsupportedMediaType)
		return
	}
	var a flow.Answer
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&a); err != nil {
		http.Error(w, "bad answer", http.StatusBadRequest)
		return
	}
	if err := s.Engine.Answer(a); err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
