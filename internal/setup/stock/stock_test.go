package stock_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/devXpro/backpocket/internal/setup/fakeworld"
	"github.com/devXpro/backpocket/internal/setup/stock"
)

func start(t *testing.T) (*fakeworld.World, *stock.Client) {
	t.Helper()
	w := fakeworld.New()
	w.Start()
	t.Cleanup(w.Close)
	return w, stock.New(w.Stock.URL)
}

func TestGlance(t *testing.T) {
	w, c := start(t)
	g, err := c.ReadGlance(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if g.Model != "MU5250" || g.Firmware != "STD_PL_MU5250V1.0.0B02" || g.Login.AttemptsLeft != 5 {
		t.Fatalf("glance = %+v", g)
	}

	// Without the anonymous uci read: the login page's own files.
	w.UCIDenied = true
	g, err = c.ReadGlance(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if g.Model != "MU5250" || stock.FirmwareKey(g.Firmware) != "STDPLMU5250V1.0.0B02" {
		t.Fatalf("fallback glance = %+v", g)
	}
}

func TestFirmwareKey(t *testing.T) {
	for _, s := range []string{"STD_PL_MU5250V1.0.0B02", "BD_STDPLMU5250V1.0.0B02", "WEB_STDPLMU5250V1.0.0B02", " std_pl_mu5250v1.0.0b02 "} {
		if got := stock.FirmwareKey(s); got != "STDPLMU5250V1.0.0B02" {
			t.Errorf("FirmwareKey(%q) = %q", s, got)
		}
	}
}

func TestNotARouter(t *testing.T) {
	c := stock.New("http://127.0.0.1:1")
	c.HTTP.Timeout = time.Second
	if _, err := c.ReadGlance(context.Background()); err == nil {
		t.Fatal("nothing listens, yet a glance")
	}
}

func TestLoginAndUSB(t *testing.T) {
	w, c := start(t)
	ctx := context.Background()
	if err := c.SetUSBMode(ctx, "debug"); !errors.Is(err, stock.ErrSessionExpired) {
		t.Fatalf("USB call before login: %v", err)
	}
	if err := c.Login(ctx, "admin-pass"); err != nil {
		t.Fatal(err)
	}
	if mode, err := c.USBMode(ctx); err != nil || mode != "user" {
		t.Fatalf("list: %q %v", mode, err)
	}
	if err := c.SetUSBMode(ctx, "debug"); err != nil {
		t.Fatal(err)
	}
	if w.USBMode != "debug" {
		t.Fatalf("usb mode %q", w.USBMode)
	}
	w.ExpireSessions()
	if err := c.SetUSBMode(ctx, "user"); !errors.Is(err, stock.ErrSessionExpired) {
		t.Fatalf("after expiry: %v", err)
	}
	if err := c.Login(ctx, "admin-pass"); err != nil {
		t.Fatal(err)
	}
	c.Logout(ctx)
	if c.SignedIn() {
		t.Fatal("still signed in")
	}
	for _, call := range w.UbusLog {
		if strings.Contains(call, "admin-pass") {
			t.Fatal("password in a call log")
		}
	}
}

func TestCRLFPasswordNormalised(t *testing.T) {
	w, c := start(t)
	w.Password = "a\nb"
	if err := c.Login(context.Background(), "a\r\nb"); err != nil {
		t.Fatal(err)
	}
}

func TestWrongPasswordAndLockout(t *testing.T) {
	w, c := start(t)
	ctx := context.Background()
	for left := 4; left >= 1; left-- {
		err := c.Login(ctx, "nope")
		var wrong *stock.WrongPasswordError
		if !errors.As(err, &wrong) || wrong.AttemptsLeft != left {
			t.Fatalf("attempt: %v, want %d left", err, left)
		}
	}
	err := c.Login(ctx, "nope")
	var locked *stock.LockedError
	if !errors.As(err, &locked) || locked.Seconds < 299 {
		t.Fatalf("fifth failure: %v", err)
	}
	// While locked, the right password isn't even sent.
	before := len(w.UbusLog)
	err = c.Login(ctx, "admin-pass")
	if !errors.As(err, &locked) {
		t.Fatalf("while locked: %v", err)
	}
	for _, call := range w.UbusLog[before:] {
		if call == "zwrt_web web_login" {
			t.Fatal("a password went out during the lock")
		}
	}
	// Each Login sends the password exactly once.
	count := 0
	for _, call := range w.UbusLog {
		if call == "zwrt_web web_login" {
			count++
		}
	}
	if count != 5 {
		t.Fatalf("%d logins sent, want 5", count)
	}
}

func TestNoUSBCall(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*fakeworld.World)
		list  bool
	}{
		{"object missing", func(w *fakeworld.World) { w.NoUSBCall = true }, false},
		{"set refused", func(w *fakeworld.World) { w.SetRefused = true }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, c := start(t)
			tc.setup(w)
			ctx := context.Background()
			if err := c.Login(ctx, "admin-pass"); err != nil {
				t.Fatal(err)
			}
			if _, err := c.USBMode(ctx); (err == nil) != tc.list {
				t.Fatalf("list: %v", err)
			}
			if err := c.SetUSBMode(ctx, "debug"); !errors.Is(err, stock.ErrNotOffered) {
				t.Fatalf("set: %v", err)
			}
			if w.USBMode != "user" {
				t.Fatal("mode changed")
			}
		})
	}
}

func TestReachable(t *testing.T) {
	w, c := start(t)
	if !c.Reachable(context.Background()) {
		t.Fatal("up, yet unreachable")
	}
	w.Lock()
	w.Unreachable = true
	w.Unlock()
	if c.Reachable(context.Background()) {
		t.Fatal("down, yet reachable")
	}
}
