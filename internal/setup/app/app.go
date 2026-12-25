// Package app wires Backpocket Setup together: one instance per user, the
// engine, the page server, the browser, and a clean exit.
package app

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/devXpro/backpocket/internal/setup/desktop"
	"github.com/devXpro/backpocket/internal/setup/flow"
	"github.com/devXpro/backpocket/internal/setup/ui"
)

// Options are the program's own settings.
type Options struct {
	StateDir  string        // where the running instance's address is kept
	NoBrowser bool          // print the address instead of opening it
	Grace     time.Duration // how long to stay after the page is closed
}

// Run runs Setup until the page is closed (and the router isn't mid-change)
// or the process is interrupted.
func Run(cfg flow.Config, opt Options) error {
	page, note := ui.Handover(opt.StateDir, cfg.SetupVersion, cfg.Payload.Version)
	if note != "" {
		fmt.Fprintln(os.Stderr, note)
	}
	if page != "" {
		if opt.NoBrowser {
			fmt.Println(page)
			return nil
		}
		return desktop.OpenURL(page)
	}
	e := flow.New(cfg)
	srv := &ui.Server{Engine: e, Grace: opt.Grace}
	ln, err := srv.Listen()
	if err != nil {
		return err
	}
	release, err := ui.Claim(opt.StateDir, srv.URL())
	if err != nil {
		return err
	}
	defer release()

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	go func() {
		<-srv.Quit()
		cancel()
	}()
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		e.Run(ctx)
	}()
	fmt.Println(srv.URL())
	if !opt.NoBrowser {
		if err := desktop.OpenURL(srv.URL()); err != nil {
			fmt.Fprintln(os.Stderr, "Open this address in your browser:", srv.URL())
		}
	}
	err = srv.Serve(ctx, ln)
	cancel()
	select {
	case <-runDone:
	case <-time.After(3 * time.Second):
	}
	e.Shutdown()
	return err
}
