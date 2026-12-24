package flow

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/devXpro/backpocket/internal/setup/adb"
	"github.com/devXpro/backpocket/internal/setup/bpapi"
)

// steps is a progress list on screen.
type steps struct {
	e    *Engine
	name string
	list []Step
	data map[string]any
}

func (e *Engine) newSteps(name string, data map[string]any, ids ...string) *steps {
	st := &steps{e: e, name: name, data: data}
	for _, id := range ids {
		st.list = append(st.list, Step{ID: id, State: "todo"})
	}
	e.show(screen{Name: name, Steps: st.copy(), Data: data}, nil)
	return st
}

func (st *steps) copy() []Step { return append([]Step(nil), st.list...) }

func (st *steps) set(id, state, note string) {
	for i := range st.list {
		if st.list[i].ID == id {
			st.list[i].State, st.list[i].Note = state, note
			if state == "active" {
				st.list[i].Since = time.Now().UnixMilli()
			}
		}
	}
	list := st.copy()
	st.e.update(func(s *State) {
		if s.Screen == st.name {
			s.Steps = list
		}
	})
}

// run marks id active, runs f, and marks the result.
func (st *steps) run(id string, f func() error) error {
	st.set(id, "active", "")
	if err := f(); err != nil {
		st.set(id, "failed", "")
		return err
	}
	st.set(id, "done", "")
	return nil
}

// check pushes the payload, proves it runs on the router, and reads
// selfcheck. Problems stop here; conflicts are the user's call.
func (s *session) check(ctx context.Context, withSelfcheck bool) (selfcheck, error) {
	ids := []string{"push", "selftest"}
	if withSelfcheck {
		ids = append(ids, "selfcheck")
	}
	st := s.e.newSteps("checking", nil, ids...)
	if err := st.run("push", func() error { return s.stage(ctx) }); err != nil {
		return selfcheck{}, fail("err.push", err)
	}
	if err := st.run("selftest", func() error {
		_, err := s.must(ctx, stageBin+" selftest")
		return err
	}); err != nil {
		return selfcheck{}, fail("err.selftest", err)
	}
	var sc selfcheck
	if withSelfcheck {
		if err := st.run("selfcheck", func() error { return s.bp(ctx, stageBin, "selfcheck", &sc) }); err != nil {
			return sc, fail("err.selfcheck", err)
		}
	}
	return sc, nil
}

// install is Install, Repair and Update by cable: the same path, and what
// it copies depends on what is on the router.
func (e *Engine) install(ctx context.Context, kind string, r *Router, t Target) (err error) {
	e.setOp(kind, nil)
	s, err := e.connect(ctx, "install", r, t)
	if err != nil {
		return err
	}
	rebooted := false
	defer func() {
		if !rebooted {
			s.finish(ctx)
		}
		s.password = ""
	}()

	sc, err := s.check(ctx, true)
	if err != nil {
		return err
	}
	if len(sc.Problems) > 0 {
		_, err := e.ask(ctx, screen{Name: "problems", Data: map[string]any{"problems": sc.Problems}}, "home")
		if err != nil {
			return err
		}
		return errBack
	}
	if names := sc.conflictNames(); len(names) > 0 {
		a, err := e.ask(ctx, screen{Name: "conflicts", Data: map[string]any{"conflicts": names}}, "continue", "home")
		if err != nil {
			return err
		}
		if a.Action != "continue" {
			return errBack
		}
	}

	// What is there now.
	current, err := s.installed(ctx)
	if err != nil {
		return fail("err.usb_lost", err)
	}
	// The old /data/homenet install moves over, unless a Backpocket daemon
	// already runs from /data/backpocket: migrate refuses then
	// (backpocket_running), and hook install still drops the old hook line.
	legacy := sc.Installs.Homenet.Present && !sc.Installs.Backpocket.Running
	auto := s.autoUpdates(ctx)
	want := e.cfg.Payload.Version
	copyFiles := current == "" || compareVersions(current, want) < 0
	plan := map[string]any{
		"copy": copyFiles, "from": current, "to": want, "migrate": legacy, "autoUpdates": auto,
	}
	a, err := e.ask(ctx, screen{Name: "ready", Data: plan}, "install", "home")
	if err != nil {
		return err
	}
	if a.Action != "install" {
		return errBack
	}
	turnOffUpdates := a.Options["autoUpdatesOff"] && auto == "1"

	ids := []string{"files"}
	if legacy {
		ids = append(ids, "migrate")
	}
	ids = append(ids, "hook")
	if turnOffUpdates {
		ids = append(ids, "updates")
	}
	ids = append(ids, "restart", "online", "verify")
	st := e.newSteps("working", plan, ids...)

	bin := stageBin
	err = st.run("files", func() error {
		if _, err := s.must(ctx, "mkdir -p "+installDir); err != nil {
			return err
		}
		if !copyFiles {
			return nil
		}
		// /tmp and /data are different filesystems: copy under a temporary
		// name next to the target, then rename over it. A rename never
		// touches a running binary or a launcher a shell is reading.
		for _, f := range [][2]string{{stageBin, installBin}, {stageStart, installDir + "/start.sh"}} {
			if _, err := s.must(ctx, "mv "+f[0]+" "+f[1]+".new"); err != nil {
				return err
			}
			if _, err := s.must(ctx, "mv "+f[1]+".new "+f[1]); err != nil {
				return err
			}
		}
		bin = installBin
		return nil
	})
	if err != nil {
		return fail("err.files", err)
	}
	if legacy {
		var m struct {
			Migrated bool     `json:"migrated"`
			Items    []string `json:"items"`
		}
		if err := st.run("migrate", func() error { return s.bp(ctx, bin, "migrate", &m) }); err != nil {
			return fail("err.migrate", err)
		}
	}
	var h struct {
		Hook string `json:"hook"`
	}
	if err := st.run("hook", func() error {
		// New files just placed (or settings just migrated): --fresh also
		// clears the update leftovers. A repair keeps them, so an unfinished
		// update's safety net survives.
		cmd := "hook install"
		if copyFiles || legacy {
			cmd = "hook install --fresh"
		}
		if err := s.bp(ctx, bin, cmd, &h); err != nil {
			return err
		}
		if h.Hook != "installed" {
			return fmt.Errorf("hook is %q after install", h.Hook)
		}
		return nil
	}); err != nil {
		if errCode(err) == "rclocal_unusual" {
			return s.unusualRCLocal(ctx, bin, current == "" && !legacy, err)
		}
		return fail("err.hook", err)
	}
	if turnOffUpdates {
		if err := st.run("updates", func() error {
			if _, err := s.ubus(ctx, "zwrt_zte_dm", "set_update_mode", `{"dm_update_mode":"0"}`); err != nil {
				return err
			}
			if got := s.autoUpdates(ctx); got != "0" {
				return fmt.Errorf("the setting reads %q after the change", got)
			}
			return nil
		}); err != nil {
			return fail("err.updates", err)
		}
	}
	_, _ = s.sh(ctx, "rm -rf "+stageDir)

	if err := st.run("restart", func() error { return s.reboot(ctx) }); err != nil {
		return fail("err.restart", err)
	}
	rebooted = true
	s.debugOn = false
	e.setBusy(false)
	if err := st.run("online", func() error { return e.waitBack(ctx, s) }); err != nil {
		return fail("err.not_back", err)
	}
	var got bpapi.System
	if err := st.run("verify", func() error {
		var err error
		got, err = e.waitBackpocket(ctx, s)
		if err != nil {
			return err
		}
		if got.Version != want {
			return fmt.Errorf("the router runs %s, expected %s", got.Version, want)
		}
		return nil
	}); err != nil {
		return fail("err.verify", err)
	}
	_, err = e.ask(ctx, screen{Name: "done", Data: map[string]any{
		"url": t.BackpocketURL, "version": got.Version, "migrated": legacy, "updatesOff": turnOffUpdates,
	}}, "home")
	if err != nil {
		return err
	}
	return errBack
}

// reboot restarts the router with the stock web's own call, which also puts
// the USB port back into its normal mode.
func (s *session) reboot(ctx context.Context) error {
	_, err := s.ubus(ctx, "zwrt_mc.device.manager", "device_reboot", `{"moduleName":"web"}`)
	if errors.Is(err, adb.ErrLost) {
		return nil // the router went down while answering
	}
	return err
}

// waitBack waits for the router to go down and come back on the network.
func (e *Engine) waitBack(ctx context.Context, s *session) error {
	tm := e.cfg.Timing
	down := false
	deadline := time.Now().Add(tm.RebootDown)
	for time.Now().Before(deadline) {
		if !s.stock.Reachable(ctx) {
			down = true
			break
		}
		if err := sleep(ctx, tm.Poll); err != nil {
			return err
		}
	}
	if !down {
		return fmt.Errorf("the router didn't restart")
	}
	deadline = time.Now().Add(tm.RebootUp)
	for time.Now().Before(deadline) {
		if s.stock.Reachable(ctx) {
			return nil
		}
		if err := sleep(ctx, tm.Poll); err != nil {
			return err
		}
	}
	return fmt.Errorf("the router isn't back after %s", tm.RebootUp)
}

// waitBackpocket waits for Backpocket on :9191 and reads its version with
// the admin password (once it answers).
func (e *Engine) waitBackpocket(ctx context.Context, s *session) (bpapi.System, error) {
	tm := e.cfg.Timing
	c := e.bpClient(s.t)
	deadline := time.Now().Add(tm.BPWait)
	for time.Now().Before(deadline) {
		if c.Probe(ctx) == bpapi.Current {
			return c.Version(ctx, s.password)
		}
		if err := sleep(ctx, tm.Poll); err != nil {
			return bpapi.System{}, err
		}
	}
	return bpapi.System{}, fmt.Errorf("no answer on port 9191 within %s", tm.BPWait)
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// remove takes Backpocket off the router: its own uninstall, a reboot, and
// a check that nothing answers on :9191 any more.
func (e *Engine) remove(ctx context.Context, r *Router, t Target) error {
	e.setOp("remove", nil)
	a, err := e.ask(ctx, screen{Name: "remove-confirm"}, "continue", "home")
	if err != nil {
		return err
	}
	if a.Action != "continue" {
		return errBack
	}
	s, err := e.connect(ctx, "remove", r, t)
	if err != nil {
		return err
	}
	rebooted := false
	defer func() {
		if !rebooted {
			s.finish(ctx)
		}
		s.password = ""
	}()
	if _, err := s.check(ctx, false); err != nil {
		return err
	}
	st := e.newSteps("removing", nil, "uninstall", "restart", "online", "gone")
	var out struct {
		Removed  []string `json:"removed"`
		HookLeft bool     `json:"hook_left"`
	}
	if err := st.run("uninstall", func() error { return s.bp(ctx, stageBin, "uninstall", &out) }); err != nil {
		return fail("err.uninstall", err)
	}
	_, _ = s.sh(ctx, "rm -rf "+stageDir)
	if err := st.run("restart", func() error { return s.reboot(ctx) }); err != nil {
		return fail("err.restart", err)
	}
	rebooted = true
	s.debugOn = false
	e.setBusy(false)
	if err := st.run("online", func() error { return e.waitBack(ctx, s) }); err != nil {
		return fail("err.not_back", err)
	}
	if err := st.run("gone", func() error {
		c := e.bpClient(t)
		deadline := time.Now().Add(e.cfg.Timing.GoneWait)
		for time.Now().Before(deadline) {
			if c.Probe(ctx) != bpapi.Absent {
				return fmt.Errorf("something still answers on port 9191")
			}
			if err := sleep(ctx, e.cfg.Timing.Poll); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return fail("err.still_there", err)
	}
	_, err = e.ask(ctx, screen{Name: "removed", Data: map[string]any{"removed": out.Removed, "hookLeft": out.HookLeft}}, "home")
	if err != nil {
		return err
	}
	return errBack
}

// unusualRCLocal handles "hook install" refusing an rc.local that isn't
// shaped like the stock file (rclocal_unusual: the core changed nothing).
// Backpocket couldn't start by itself, so the install stops like on a
// selfcheck problem. On a router that had no Backpocket before, the files
// just placed come off again with "backpocket uninstall", which leaves it as
// it was. A router that already had one (or the old homenet, whose settings
// moved over) keeps its files: removing them would delete the owner's
// settings. No reboot; the deferred finish puts the USB mode back.
func (s *session) unusualRCLocal(ctx context.Context, bin string, fresh bool, cause error) error {
	if fresh {
		if err := s.bp(ctx, bin, "uninstall", nil); err != nil {
			return fail("err.rclocal_unusual", fmt.Errorf("%v; undoing the copy failed: %v", cause, err))
		}
	}
	return fail("err.rclocal_unusual", cause)
}
