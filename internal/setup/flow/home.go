package flow

import (
	"context"
	"errors"
	"sync"

	"github.com/devXpro/backpocket/internal/setup/adb"
	"github.com/devXpro/backpocket/internal/setup/bpapi"
	"github.com/devXpro/backpocket/internal/setup/stock"
)

// SupportedModel is the only model Backpocket runs on today.
const SupportedModel = "MU5250"

// TestedFirmware is the firmware Backpocket was tested on (FirmwareKey form).
var TestedFirmware = map[string]bool{"STDPLMU5250V1.0.0B02": true}

type found struct {
	t Target
	g stock.Glance
}

// discover looks for a ZTE router at every target at once, anonymously.
func (e *Engine) discover(ctx context.Context) (*Router, Target, bool) {
	e.show(screen{Name: "searching"}, nil)
	targets := e.cfg.Targets()
	results := make([]*found, len(targets))
	var wg sync.WaitGroup
	for i, t := range targets {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c := e.stockClient(t)
			if g, err := c.ReadGlance(ctx); err == nil {
				results[i] = &found{t: t, g: g}
			}
		}()
	}
	wg.Wait()
	var hit *found
	for _, r := range results {
		if r != nil {
			hit = r
			break
		}
	}
	if hit == nil {
		_, _ = e.ask(ctx, screen{Name: "no-router"}, "rescan")
		return nil, Target{}, false
	}
	r := &Router{
		Host: hit.t.Host, Model: hit.g.Model, Firmware: hit.g.Firmware,
		Supported: hit.g.Model == SupportedModel,
		Tested:    TestedFirmware[stock.FirmwareKey(hit.g.Firmware)],
	}
	r.Backpocket = e.bpClient(hit.t).Probe(ctx).String()
	r.URL = hit.t.BackpocketURL
	e.setOp("", r)
	return r, hit.t, true
}

func (e *Engine) stockClient(t Target) *stock.Client {
	c := stock.New(t.StockURL)
	c.HTTP = e.cfg.HTTP
	return c
}

func (e *Engine) bpClient(t Target) *bpapi.Client {
	c := bpapi.New(t.BackpocketURL)
	c.HTTP.Timeout = e.cfg.Timing.Request
	return c
}

// home shows the start screen and returns the picked action.
func (e *Engine) home(ctx context.Context, r *Router) (string, error) {
	if !r.Supported {
		_, err := e.ask(ctx, screen{Name: "unsupported"}, "rescan")
		if err != nil {
			return "", err
		}
		return "", errBack
	}
	var actions []string
	switch r.Backpocket {
	case "absent":
		actions = []string{"install", "repair", "remove", "diagnostics"}
	case "legacy":
		actions = []string{"update", "remove", "diagnostics"}
	default:
		actions = []string{"update", "remove", "diagnostics"}
	}
	a, err := e.ask(ctx, screen{Name: "home"}, append(actions, "rescan")...)
	if err != nil {
		return "", err
	}
	if a.Action == "rescan" {
		return "", errBack
	}
	if e.cfg.Payload.Dev && !e.cfg.AllowDevPayload {
		_, _ = e.ask(ctx, screen{Name: "failed", Error: &Problem{Key: "err.dev_build"}}, "home")
		return "", errBack
	}
	return a.Action, nil
}

// startADB begins getting adb right away, before anything touches the USB
// port: the computer may get its internet through that port.
func (e *Engine) startADB(ctx context.Context) {
	e.adbOnce.Do(func() {
		e.adbStart = func() {
			e.mu.Lock()
			e.adbDone = make(chan struct{})
			done := e.adbDone
			e.mu.Unlock()
			go func() {
				defer close(done)
				var path string
				var err error
				if e.cfg.ADBPath != "" {
					path = e.cfg.ADBPath
				} else {
					path, err = e.cfg.Fetcher.Ensure(ctx, func(d, t int64) {
						e.update(func(st *State) {
							if st.Screen == "prepare" {
								st.Progress = &Progress{Done: d, Total: t}
							}
						})
					})
				}
				e.mu.Lock()
				e.adbPath, e.adbErr = path, err
				e.mu.Unlock()
			}()
		}
		e.adbStart()
	})
}

// adbTool waits for the download (the "prepare" screen shows progress),
// offering a retry when it failed.
func (e *Engine) adbTool(ctx context.Context) (adb.Tool, error) {
	for {
		e.mu.Lock()
		done := e.adbDone
		e.mu.Unlock()
		select {
		case <-done:
		default:
			wctx, cancel := context.WithCancel(ctx)
			e.show(screen{Name: "prepare", Progress: &Progress{}}, cancel)
			select {
			case <-done:
				cancel()
			case <-wctx.Done():
				cancel()
				if ctx.Err() != nil {
					return adb.Tool{}, ctx.Err()
				}
				return adb.Tool{}, errBack
			}
		}
		e.mu.Lock()
		path, err := e.adbPath, e.adbErr
		e.mu.Unlock()
		if err == nil {
			return adb.Tool{Path: path, Env: e.cfg.ADBEnv}, nil
		}
		key := "err.download"
		if errors.Is(err, adb.ErrNoBuildForPlatform) {
			key = "err.no_adb_build"
		}
		a, aerr := e.ask(ctx, screen{Name: "failed", Error: &Problem{Key: key, Detail: err.Error()}}, "retry", "home")
		if aerr != nil {
			return adb.Tool{}, aerr
		}
		if a.Action == "home" {
			return adb.Tool{}, errBack
		}
		e.adbStart()
	}
}
