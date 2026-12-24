// Package flow is Backpocket Setup's brain: it finds the router, asks the
// user what it needs (one screen at a time), and runs install, repair,
// update, remove and diagnostics through the router's own features: the
// stock login, the stock USB debugging call, adb, and Backpocket's router
// commands (docs/router-cli.md).
//
// The page never decides anything: it shows the State the engine publishes
// and sends back an Answer. Texts are catalog keys; the page translates.
package flow

import (
	"context"
	"errors"
	"net/http"
	"runtime"
	"sync"
	"time"

	"github.com/devXpro/backpocket/internal/setup/adb"
	"github.com/devXpro/backpocket/internal/setup/payload"
)

// Target is one place the router may answer.
type Target struct {
	Host          string // shown to the user, e.g. "192.168.0.1"
	StockURL      string // "http://192.168.0.1"
	BackpocketURL string // "http://192.168.0.1:9191"
}

// HostTarget is the usual target for a host.
func HostTarget(host string) Target {
	return Target{Host: host, StockURL: "http://" + host, BackpocketURL: "http://" + host + ":9191"}
}

// Timing holds every wait, so tests and the demo can run fast.
type Timing struct {
	DeviceWait time.Duration // for adb to show the router after the switch
	Poll       time.Duration // between polls
	RebootDown time.Duration // for the router to go away after the reboot call
	RebootUp   time.Duration // for the stock web to come back
	BPWait     time.Duration // for Backpocket to answer after the stock web is back
	GoneWait   time.Duration // how long Backpocket must stay silent after a removal
	Request    time.Duration // one HTTP request
}

// DefaultTiming is for a real router.
var DefaultTiming = Timing{
	DeviceWait: 45 * time.Second, Poll: time.Second, RebootDown: 90 * time.Second, RebootUp: 5 * time.Minute,
	BPWait: 4 * time.Minute, GoneWait: 90 * time.Second, Request: 5 * time.Second,
}

// Desktop opens things for the user. The UI passes package desktop.
type Desktop interface {
	Reveal(path string) error
	OpenFolder(dir string) error
	DeviceManager() error
}

// Config is everything the engine needs from outside.
type Config struct {
	Targets         func() []Target
	Payload         payload.Payload
	PayloadErr      error // a broken embedded payload: nothing may be installed
	AllowDevPayload bool  // only the demo against the fake router
	Fetcher         *adb.Fetcher
	ADBPath         string   // set: use this adb (the fake), no download
	ADBEnv          []string // extra environment for adb
	DiagDir         string   // where the diagnostics zip goes
	Desktop         Desktop
	Timing          Timing
	GOOS            string // runtime.GOOS unless testing the platform hints
	SetupVersion    string
	HTTP            *http.Client
}

// Step is one line of a progress list.
type Step struct {
	ID    string `json:"id"`
	State string `json:"state"` // todo, active, done, failed, skipped
	Note  string `json:"note,omitempty"`
	Since int64  `json:"since,omitempty"` // Unix ms when the step became active: the page shows the time spent
}

// Problem is an error to show: a catalog key and, for the details fold, the
// technical text (never a password).
type Problem struct {
	Key    string `json:"key"`
	Detail string `json:"detail,omitempty"`
}

// Router is what the home screen shows about the router.
type Router struct {
	Host       string `json:"host"`
	Model      string `json:"model"`
	Firmware   string `json:"firmware"`
	Supported  bool   `json:"supported"`
	Tested     bool   `json:"tested"`
	Backpocket string `json:"backpocket"` // absent, legacy, current
	URL        string `json:"url"`        // Backpocket's page
}

// State is what the page shows.
type State struct {
	Seq      int            `json:"seq"`
	Screen   string         `json:"screen"`
	Op       string         `json:"op,omitempty"`
	Actions  []string       `json:"actions"`
	Router   *Router        `json:"router,omitempty"`
	Steps    []Step         `json:"steps,omitempty"`
	Progress *Progress      `json:"progress,omitempty"`
	Error    *Problem       `json:"error,omitempty"`
	Data     map[string]any `json:"data,omitempty"`
	Busy     bool           `json:"busy"`
	OS       string         `json:"os"`
	Version  string         `json:"version"` // the Backpocket version Setup carries
	Setup    string         `json:"setup"`   // Setup's own version
	Dev      bool           `json:"dev"`
}

// Progress is a download's progress.
type Progress struct {
	Done  int64 `json:"done"`
	Total int64 `json:"total"`
}

// Answer is the page's reply to a screen.
type Answer struct {
	Seq      int             `json:"seq"`
	Action   string          `json:"action"`
	Password string          `json:"password,omitempty"`
	Options  map[string]bool `json:"options,omitempty"`
}

// ErrStale means the answer was for a screen that is gone.
var ErrStale = errors.New("that screen is gone")

// errBack ends an operation quietly and goes back to the start.
var errBack = errors.New("back to the start")

// Engine runs the flows. Create it with New, then Run it.
type Engine struct {
	cfg Config

	mu      sync.Mutex
	state   State
	allowed map[string]bool
	subs    map[chan State]struct{}
	answers chan Answer
	// cancel stops the current wait when the screen allows "cancel" while
	// work runs (the adb download, the device wait).
	cancel context.CancelFunc

	adbOnce    sync.Once
	adbDone    chan struct{}
	adbPath    string
	adbErr     error
	adbStarted bool // adb start-server ran
	adbStart   func()
}

// New makes an engine.
func New(cfg Config) *Engine {
	if cfg.GOOS == "" {
		cfg.GOOS = runtime.GOOS
	}
	if cfg.Timing == (Timing{}) {
		cfg.Timing = DefaultTiming
	}
	if cfg.HTTP == nil {
		cfg.HTTP = &http.Client{Timeout: cfg.Timing.Request}
	}
	e := &Engine{cfg: cfg, subs: map[chan State]struct{}{}, answers: make(chan Answer, 1)}
	e.state = State{Screen: "searching", OS: cfg.GOOS, Version: cfg.Payload.Version, Setup: cfg.SetupVersion,
		Dev: cfg.Payload.Dev, Actions: []string{}}
	return e
}

// State returns the current state.
func (e *Engine) State() State {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.state
}

// Busy reports whether the router is in the middle of a change: USB
// debugging is on or files are moving. The UI keeps running while busy, even
// with the page closed.
func (e *Engine) Busy() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.state.Busy
}

// Subscribe returns a channel that gets every new state (the latest one
// wins when the reader is slow) and a function to stop.
func (e *Engine) Subscribe() (<-chan State, func()) {
	ch := make(chan State, 1)
	e.mu.Lock()
	e.subs[ch] = struct{}{}
	ch <- e.state
	e.mu.Unlock()
	return ch, func() {
		e.mu.Lock()
		delete(e.subs, ch)
		e.mu.Unlock()
	}
}

func (e *Engine) publishLocked() {
	for ch := range e.subs {
		select {
		case <-ch:
		default:
		}
		ch <- e.state
	}
}

// Answer takes the page's reply. It must name the current screen's seq and
// one of its actions.
func (e *Engine) Answer(a Answer) error {
	e.mu.Lock()
	if a.Seq != e.state.Seq || !e.allowed[a.Action] {
		e.mu.Unlock()
		return ErrStale
	}
	if a.Action == "cancel" && e.cancel != nil {
		cancel := e.cancel
		e.cancel = nil
		e.allowed = map[string]bool{}
		e.mu.Unlock()
		cancel()
		return nil
	}
	e.allowed = map[string]bool{} // one answer per screen
	e.state.Actions = []string{}
	e.publishLocked()
	select {
	case e.answers <- a:
	default:
	}
	e.mu.Unlock()
	return nil
}

// screen describes a new screen; zero fields keep nothing from the last one
// except the router, the op and the busy flag.
type screen struct {
	Name     string
	Steps    []Step
	Progress *Progress
	Error    *Problem
	Data     map[string]any
}

// show publishes a screen that takes no answer (work in progress), or only
// "cancel" when cancel is set.
func (e *Engine) show(s screen, cancel context.CancelFunc) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.setLocked(s)
	e.allowed = map[string]bool{}
	e.cancel = cancel
	if cancel != nil {
		e.allowed["cancel"] = true
		e.state.Actions = []string{"cancel"}
	}
	e.publishLocked()
}

func (e *Engine) setLocked(s screen) {
	e.state.Seq++
	e.state.Screen = s.Name
	e.state.Steps = s.Steps
	e.state.Progress = s.Progress
	e.state.Error = s.Error
	e.state.Data = s.Data
	e.state.Actions = []string{}
}

// update changes the current screen's steps or progress in place.
func (e *Engine) update(f func(st *State)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	f(&e.state)
	e.publishLocked()
}

// ask publishes a screen and waits for one of actions.
func (e *Engine) ask(ctx context.Context, s screen, actions ...string) (Answer, error) {
	e.mu.Lock()
	select {
	case <-e.answers: // an answer to an earlier screen
	default:
	}
	e.setLocked(s)
	e.cancel = nil
	e.allowed = map[string]bool{}
	for _, a := range actions {
		e.allowed[a] = true
	}
	e.state.Actions = actions
	e.publishLocked()
	e.mu.Unlock()
	select {
	case a := <-e.answers:
		return a, nil
	case <-ctx.Done():
		return Answer{}, ctx.Err()
	}
}

func (e *Engine) setBusy(busy bool) {
	e.update(func(st *State) { st.Busy = busy })
}

func (e *Engine) setOp(op string, r *Router) {
	e.update(func(st *State) {
		st.Op = op
		if r != nil {
			st.Router = r
		}
	})
}

// Run is the main loop: find the router, show the start screen, run what the
// user picks, start over. It returns when ctx ends.
func (e *Engine) Run(ctx context.Context) {
	if e.cfg.PayloadErr == nil {
		e.startADB(ctx)
	}
	for ctx.Err() == nil {
		e.setOp("", nil)
		if e.cfg.PayloadErr != nil {
			_, _ = e.ask(ctx, screen{Name: "broken", Error: &Problem{Key: "err.payload", Detail: e.cfg.PayloadErr.Error()}})
			return
		}
		r, t, ok := e.discover(ctx)
		if !ok {
			continue
		}
		action, err := e.home(ctx, r)
		if err != nil {
			continue
		}
		var opErr error
		switch action {
		case "install", "repair", "update":
			opErr = e.install(ctx, action, r, t)
		case "remove":
			opErr = e.remove(ctx, r, t)
		case "diagnostics":
			opErr = e.diagnostics(ctx, r, t)
		}
		e.setBusy(false)
		if opErr != nil && !errors.Is(opErr, errBack) && ctx.Err() == nil {
			_, _ = e.ask(ctx, screen{Name: "failed", Error: problemOf(opErr)}, "home")
		}
	}
}

// opError carries a catalog key for an operation's failure.
type opError struct {
	key string
	err error
}

func (o *opError) Error() string {
	if o.err == nil {
		return o.key
	}
	return o.key + ": " + o.err.Error()
}

func (o *opError) Unwrap() error { return o.err }

func fail(key string, err error) error { return &opError{key: key, err: err} }

func problemOf(err error) *Problem {
	var o *opError
	if errors.As(err, &o) {
		p := &Problem{Key: o.key}
		if o.err != nil {
			p.Detail = o.err.Error()
		}
		return p
	}
	return &Problem{Key: "err.unexpected", Detail: err.Error()}
}

// Shutdown stops adb's background server, if Setup started one, so nothing
// of Setup keeps running after it quits.
func (e *Engine) Shutdown() {
	e.mu.Lock()
	path, started := e.adbPath, e.adbStarted
	e.mu.Unlock()
	if started && path != "" {
		adb.Tool{Path: path, Env: e.cfg.ADBEnv}.KillServer()
	}
}
