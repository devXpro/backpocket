package bpapi_test

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/devXpro/backpocket/internal/setup/bpapi"
	"github.com/devXpro/backpocket/internal/setup/fakeworld"
)

func TestProbeAndVersion(t *testing.T) {
	w := fakeworld.New()
	w.Start()
	defer w.Close()
	ctx := context.Background()

	c := bpapi.New(w.BPSrv.URL)
	if got := c.Probe(ctx); got != bpapi.Absent {
		t.Fatalf("nothing installed: %v", got)
	}
	w.InstallLegacy()
	if got := c.Probe(ctx); got != bpapi.Legacy {
		t.Fatalf("old build: %v", got)
	}
	w.InstallCurrent("1.2.3", true)
	if got := c.Probe(ctx); got != bpapi.Current {
		t.Fatalf("current build: %v", got)
	}
	if _, err := bpapi.New(w.BPSrv.URL).Version(ctx, "nope"); !errors.Is(err, bpapi.ErrWrongPassword) {
		t.Fatalf("wrong password: %v", err)
	}
	sys, err := c.Version(ctx, "admin-pass")
	if err != nil || sys.Version != "1.2.3" {
		t.Fatalf("version %+v, %v", sys, err)
	}
}

// The fake's stand-in for macOS Local Network permission: browsers are
// refused, Setup's own client still gets through.
func TestRefuseBrowsers(t *testing.T) {
	w := fakeworld.New()
	w.InstallCurrent("1.2.3", true)
	w.RefuseBrowsers = true
	w.Start()
	defer w.Close()
	if got := bpapi.New(w.BPSrv.URL).Probe(context.Background()); got != bpapi.Current {
		t.Fatalf("Setup's client: %v", got)
	}
	req, _ := http.NewRequest(http.MethodGet, w.BPSrv.URL+"/", nil)
	req.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh) Chrome/131")
	if resp, err := http.DefaultClient.Do(req); err == nil {
		_ = resp.Body.Close()
		t.Fatal("a browser got through")
	}
}
