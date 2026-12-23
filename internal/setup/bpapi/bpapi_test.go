package bpapi_test

import (
	"context"
	"errors"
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
