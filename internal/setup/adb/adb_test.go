package adb_test

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devXpro/backpocket/internal/setup/adb"
	"github.com/devXpro/backpocket/internal/setup/fakeworld"
)

func TestMain(m *testing.M) {
	fakeworld.RunAdbIfChild()
	os.Exit(m.Run())
}

func fakeTool(t *testing.T, setup func(*fakeworld.World)) (*fakeworld.World, adb.Tool) {
	t.Helper()
	w := fakeworld.New()
	if setup != nil {
		setup(w)
	}
	w.Start()
	t.Cleanup(w.Close)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return w, adb.Tool{Path: exe, Env: w.AdbEnv()}
}

func zipWith(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range files {
		f, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.Write([]byte(body))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestFetchVerifiesAndCaches(t *testing.T) {
	body := zipWith(t, map[string]string{"platform-tools/adb": "#!adb", "platform-tools/fastboot": "x"})
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write(body)
	}))
	defer srv.Close()
	sum := sha256.Sum256(body)
	pin := adb.Pin{Name: "pt.zip", Size: int64(len(body)), SHA256: hex.EncodeToString(sum[:]),
		Keep: []string{"platform-tools/adb"}, Dir: "pt"}
	f := adb.Fetcher{CacheDir: t.TempDir(), BaseURL: srv.URL + "/"}
	var last int64
	dir, err := f.Get(context.Background(), pin, func(done, total int64) { last = done })
	if err != nil {
		t.Fatal(err)
	}
	if last != int64(len(body)) {
		t.Fatalf("progress ended at %d", last)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "adb")); err != nil || string(b) != "#!adb" {
		t.Fatalf("adb: %q %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "fastboot")); err == nil {
		t.Fatal("extracted a file nobody asked for")
	}
	if _, err := f.Get(context.Background(), pin, nil); err != nil {
		t.Fatal(err)
	}
	if hits.Load() != 1 {
		t.Fatalf("%d downloads, want 1 (cache)", hits.Load())
	}
}

func TestFetchRejectsTamperedZip(t *testing.T) {
	body := zipWith(t, map[string]string{"platform-tools/adb": "#!adb"})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(body) }))
	defer srv.Close()
	pin := adb.Pin{Name: "pt.zip", Size: int64(len(body)), SHA256: strings.Repeat("0", 64),
		Keep: []string{"platform-tools/adb"}, Dir: "pt"}
	f := adb.Fetcher{CacheDir: t.TempDir(), BaseURL: srv.URL + "/"}
	if _, err := f.Get(context.Background(), pin, nil); !errors.Is(err, adb.ErrChecksum) {
		t.Fatalf("tampered: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.CacheDir, "pt", "adb")); err == nil {
		t.Fatal("a tampered file was kept")
	}
}

func TestPinsLookSane(t *testing.T) {
	for goos, p := range adb.PlatformTools {
		if len(p.SHA256) != 64 || p.Size < 1<<20 || !strings.Contains(p.Name, adb.PlatformToolsVersion) {
			t.Errorf("%s pin %+v", goos, p)
		}
	}
	if len(adb.USBDriver.SHA256) != 64 {
		t.Error("driver pin")
	}
}

func TestShellAndPush(t *testing.T) {
	w, tool := fakeTool(t, func(w *fakeworld.World) { w.USBMode = "debug" })
	ctx := context.Background()
	devs, err := tool.Devices(ctx)
	if err != nil || len(devs) != 1 || devs[0].Serial != fakeworld.Serial || devs[0].State != "device" {
		t.Fatalf("devices %+v %v", devs, err)
	}
	local := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(local, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := tool.Push(ctx, fakeworld.Serial, local, "/tmp/x"); err != nil {
		t.Fatal(err)
	}
	res, err := tool.Shell(ctx, fakeworld.Serial, "cat /tmp/x")
	if err != nil || res.Code != 0 || res.Out != "hello" {
		t.Fatalf("cat: %+v %v", res, err)
	}
	res, err = tool.Shell(ctx, fakeworld.Serial, "test -d "+adb.Quote("/data/homenet"))
	if err != nil || res.Code != 1 {
		t.Fatalf("test: %+v %v", res, err)
	}
	w.Lock()
	w.USBMode = "rndis"
	w.Unlock()
	if _, err := tool.Shell(ctx, fakeworld.Serial, "cat /tmp/x"); !errors.Is(err, adb.ErrLost) {
		t.Fatalf("gone: %v", err)
	}
}

func TestQuote(t *testing.T) {
	if got := adb.Quote("it's"); got != `'it'\''s'` {
		t.Fatal(got)
	}
}

func TestWaitForRouter(t *testing.T) {
	ctx := context.Background()
	t.Run("data cable", func(t *testing.T) {
		w, tool := fakeTool(t, func(w *fakeworld.World) { w.OtherDevices = []string{"PHONE1"} })
		before, err := tool.Snapshot(ctx)
		if err != nil {
			t.Fatal(err)
		}
		time.AfterFunc(100*time.Millisecond, func() {
			w.Lock()
			w.USBMode = "debug"
			w.Unlock()
		})
		serial, err := tool.WaitForRouter(ctx, before, 5*time.Second, 20*time.Millisecond)
		if err != nil || serial != fakeworld.Serial {
			t.Fatalf("serial %q %v", serial, err)
		}
	})
	t.Run("charge-only cable", func(t *testing.T) {
		_, tool := fakeTool(t, func(w *fakeworld.World) { w.DataCable, w.USBMode = false, "debug" })
		if _, err := tool.WaitForRouter(ctx, nil, 300*time.Millisecond, 20*time.Millisecond); !errors.Is(err, adb.ErrNoDevice) {
			t.Fatalf("charge-only: %v", err)
		}
	})
	t.Run("no permission", func(t *testing.T) {
		_, tool := fakeTool(t, func(w *fakeworld.World) { w.NoPermission, w.USBMode = true, "debug" })
		if _, err := tool.WaitForRouter(ctx, nil, 300*time.Millisecond, 20*time.Millisecond); !errors.Is(err, adb.ErrNoPermission) {
			t.Fatalf("permission: %v", err)
		}
	})
}
