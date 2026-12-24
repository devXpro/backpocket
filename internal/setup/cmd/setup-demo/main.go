// Command setup-demo runs Backpocket Setup against the fake router, for
// development and screenshots. It never talks to a real router or USB
// device: the router is fakeworld, and adb is this binary itself.
//
//	go run ./internal/setup/cmd/setup-demo -scenario fresh
package main

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"time"

	"github.com/devXpro/backpocket/internal/setup/adb"
	"github.com/devXpro/backpocket/internal/setup/app"
	"github.com/devXpro/backpocket/internal/setup/fakeworld"
	"github.com/devXpro/backpocket/internal/setup/flow"
	"github.com/devXpro/backpocket/internal/setup/payload"
)

type logDesktop struct{}

func (logDesktop) Reveal(p string) error     { fmt.Println("demo: reveal", p); return nil }
func (logDesktop) OpenFolder(p string) error { fmt.Println("demo: open folder", p); return nil }
func (logDesktop) DeviceManager() error      { fmt.Println("demo: device manager"); return nil }

func main() {
	fakeworld.RunAdbIfChild()
	scenario := flag.String("scenario", "fresh", "fresh, searching, legacy, current, repair, nocall, setrefused, untested, unsupported, norouter, charge, permission, problems, conflicts, lockout, download, windows, notback, blocked, slowreboot")
	goos := flag.String("os", runtime.GOOS, "the computer the page pretends to run on (darwin, windows, linux)")
	browser := flag.Bool("browser", false, "open the page in the default browser")
	flag.Parse()

	w := fakeworld.New()
	w.RebootDelay = 3 * time.Second
	w.ShellDelay = 250 * time.Millisecond // slow enough to see the progress lists
	w.LoginDelay = 1500 * time.Millisecond
	switch *scenario {
	case "legacy":
		w.InstallLegacy()
	case "current":
		w.InstallCurrent("0.0.0-dev", true)
	case "repair":
		w.InstallCurrent("0.0.0-dev", false)
	case "nocall":
		w.NoUSBCall = true
	case "setrefused":
		w.SetRefused = true
	case "untested":
		w.Firmware = "CN_MU5250V1.0.0B27"
	case "unsupported":
		w.Model = "MU5120"
	case "charge", "windows":
		w.DataCable = false
	case "permission":
		w.NoPermission = true
	case "problems":
		w.Problems = []string{"low_space", "rclocal_readonly"}
	case "conflicts":
		w.Conflicts = []string{"openu60", "dropbear"}
	case "lockout":
		w.FailsLeft = 2
	case "blocked":
		w.RefuseBrowsers = true
	case "notback", "slowreboot":
		w.RebootDelay = time.Hour
	}
	if *scenario == "windows" {
		*goos = "windows"
	}
	w.Start()
	defer w.Close()

	p, err := payload.Load()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	target := flow.Target{Host: "192.168.0.1", StockURL: w.Stock.URL, BackpocketURL: w.BPSrv.URL}
	switch *scenario {
	case "norouter":
		target = flow.Target{Host: "192.168.0.1", StockURL: "http://127.0.0.1:1", BackpocketURL: "http://127.0.0.1:1"}
	case "searching":
		// A router that never answers: the search screen stays up.
		hang := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { time.Sleep(time.Hour) }))
		target = flow.Target{Host: "192.168.0.1", StockURL: hang.URL, BackpocketURL: hang.URL}
	}
	state, err := os.MkdirTemp("", "setup-demo-*")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer func() { _ = os.RemoveAll(state) }()
	cfg := flow.Config{
		Targets:         func() []flow.Target { return []flow.Target{target} },
		Payload:         p,
		AllowDevPayload: true,
		ADBPath:         exe,
		ADBEnv:          w.AdbEnv(),
		DiagDir:         state,
		Desktop:         logDesktop{},
		GOOS:            *goos,
		SetupVersion:    "demo",
		Timing: flow.Timing{
			DeviceWait: 4 * time.Second, Poll: 300 * time.Millisecond, RebootDown: 20 * time.Second,
			RebootUp: 8 * time.Second, BPWait: 20 * time.Second, GoneWait: 2 * time.Second, Request: 2 * time.Second,
		},
	}
	switch *scenario {
	case "download":
		cfg.ADBPath = ""
		cfg.Fetcher = slowDownload(state, exe)
	case "searching":
		cfg.Timing.Request = time.Hour
	case "slowreboot":
		cfg.Timing.RebootUp = time.Hour
	case "windows":
		cfg.Fetcher = fakeDriver(state)
	}
	if err := app.Run(cfg, app.Options{StateDir: state, NoBrowser: !*browser, Grace: time.Hour}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// slowDownload serves a pretend platform-tools zip slowly, so the download
// screen can be seen. The "adb" inside is this binary, so the flow goes on.
func slowDownload(cache, exe string) *adb.Fetcher {
	bin, err := os.ReadFile(exe)
	if err != nil {
		panic(err)
	}
	name := "adb"
	if runtime.GOOS == "windows" {
		name = "adb.exe"
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	f, _ := zw.Create("platform-tools/" + name)
	_, _ = f.Write(bin)
	_ = zw.Close()
	body := buf.Bytes()
	sum := sha256.Sum256(body)
	adb.PlatformTools[runtime.GOOS] = adb.Pin{
		Name: "demo-platform-tools.zip", Size: int64(len(body)), SHA256: hex.EncodeToString(sum[:]),
		Keep: []string{"platform-tools/" + name}, Dir: "demo-platform-tools",
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		chunk := len(body) / 120
		for i := 0; i < len(body); i += chunk {
			end := min(i+chunk, len(body))
			_, _ = w.Write(body[i:end])
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			time.Sleep(250 * time.Millisecond)
		}
	}))
	return &adb.Fetcher{CacheDir: cache, BaseURL: srv.URL + "/"}
}

// fakeDriver serves a pretend Google USB driver zip, slowly, for the
// Windows driver screens.
func fakeDriver(cache string) *adb.Fetcher {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, name := range adb.USBDriver.Keep {
		f, _ := zw.Create(name)
		_, _ = f.Write(bytes.Repeat([]byte("demo "), 20000))
	}
	_ = zw.Close()
	body := buf.Bytes()
	sum := sha256.Sum256(body)
	adb.USBDriver = adb.Pin{
		Name: "demo-usb-driver.zip", Size: int64(len(body)), SHA256: hex.EncodeToString(sum[:]),
		Keep: adb.USBDriver.Keep, Dir: "demo-usb-driver",
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		chunk := len(body) / 40
		for i := 0; i < len(body); i += chunk {
			_, _ = w.Write(body[i:min(i+chunk, len(body))])
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			time.Sleep(150 * time.Millisecond)
		}
	}))
	return &adb.Fetcher{CacheDir: cache, BaseURL: srv.URL + "/"}
}
