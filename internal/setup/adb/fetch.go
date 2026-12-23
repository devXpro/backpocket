// Package adb gets Google's official adb (platform-tools) into the user's
// cache, checks it against pinned checksums, and drives it: the device wait,
// push and shell. On Windows it also fetches Google's USB driver.
package adb

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// GoogleRepo is where Google's SDK repository serves its zips.
const GoogleRepo = "https://dl.google.com/android/repository/"

// Pin is one download with the size and sha256 it must have. The sizes and
// SHA-1s match Google's repository2-3.xml / addon2-3.xml; the sha256s were
// computed from the same files on 2026-12-23.
type Pin struct {
	Name   string   // file name under GoogleRepo
	Size   int64    // bytes
	SHA256 string   // lower-case hex
	Keep   []string // files to extract, relative to the zip root
	Dir    string   // folder in the cache
}

// PlatformToolsVersion is the pinned release (Google's stable channel on
// 2026-12-23).
const PlatformToolsVersion = "37.0.3"

// PlatformTools are the pinned platform-tools zips by GOOS. Linux arm64 has no
// official build: it uses the system's adb.
var PlatformTools = map[string]Pin{
	"darwin": {
		Name: "platform-tools_r37.0.3-darwin.zip", Size: 16597626,
		SHA256: "df21339b9371fef9b19264404338dc686f59a88a1dce634b963da344909001d6",
		Keep:   []string{"platform-tools/adb"}, Dir: "platform-tools-r37.0.3",
	},
	"linux": {
		Name: "platform-tools_r37.0.3-linux.zip", Size: 9571024,
		SHA256: "214548146cadb2ca3508143d8a1d4be4c59de5bb837253e3ede89ed74cf450d1",
		Keep:   []string{"platform-tools/adb"}, Dir: "platform-tools-r37.0.3",
	},
	"windows": {
		Name: "platform-tools_r37.0.3-win.zip", Size: 8188601,
		SHA256: "89d108360a3bf2924d3bea837239edaccc22fd6ff5befd3787c4348a9fe4f09d",
		Keep:   []string{"platform-tools/adb.exe", "platform-tools/AdbWinApi.dll", "platform-tools/AdbWinUsbApi.dll"},
		Dir:    "platform-tools-r37.0.3",
	},
}

// USBDriver is Google's USB driver for Windows, revision 13.
var USBDriver = Pin{
	Name: "usb_driver_r13-windows.zip", Size: 8682039,
	SHA256: "360b01d3dfb6c41621a3a64ae570dfac2c9a40cca1b5a1f136ae90d02f5e9e0b",
	Keep: []string{
		"usb_driver/android_winusb.inf", "usb_driver/androidwinusb86.cat", "usb_driver/androidwinusba64.cat",
		"usb_driver/source.properties",
		"usb_driver/amd64/WUDFUpdate_01009.dll", "usb_driver/amd64/winusbcoinstaller2.dll",
		"usb_driver/amd64/WdfCoInstaller01009.dll",
		"usb_driver/i386/WUDFUpdate_01009.dll", "usb_driver/i386/winusbcoinstaller2.dll",
		"usb_driver/i386/WdfCoInstaller01009.dll",
	},
	Dir: "usb_driver-r13",
}

// ErrNoBuildForPlatform means Google has no adb for this computer (Linux on
// ARM) and the system has none installed either.
var ErrNoBuildForPlatform = errors.New("no official adb for this computer, and none installed")

// ErrChecksum means a download didn't match its pin.
var ErrChecksum = errors.New("the download doesn't match its checksum")

// Progress reports download progress in bytes.
type Progress func(done, total int64)

// Fetcher downloads pinned zips into a cache folder.
type Fetcher struct {
	CacheDir string // e.g. <user cache>/Backpocket Setup
	BaseURL  string // GoogleRepo unless testing
	HTTP     *http.Client
}

// DefaultCacheDir is "<user cache dir>/Backpocket Setup".
func DefaultCacheDir() (string, error) {
	base, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "Backpocket Setup"), nil
}

// Get makes sure pin's files are in the cache and returns their folder.
// A finished, checked earlier download is reused without any network.
func (f *Fetcher) Get(ctx context.Context, pin Pin, progress Progress) (string, error) {
	dir := filepath.Join(f.CacheDir, pin.Dir)
	marker := filepath.Join(dir, ".verified-"+pin.SHA256[:16])
	if _, err := os.Stat(marker); err == nil {
		return dir, nil
	}
	if err := os.MkdirAll(f.CacheDir, 0o755); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(f.CacheDir, "download-*.zip")
	if err != nil {
		return "", err
	}
	defer func() {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
	}()
	if err := f.download(ctx, pin, tmp, progress); err != nil {
		return "", err
	}
	_ = os.RemoveAll(dir)
	if err := extract(tmp, pin, dir); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	if err := os.WriteFile(marker, []byte(pin.Name+"\n"), 0o644); err != nil {
		return "", err
	}
	return dir, nil
}

func (f *Fetcher) download(ctx context.Context, pin Pin, out *os.File, progress Progress) error {
	base := f.BaseURL
	if base == "" {
		base = GoogleRepo
	}
	client := f.HTTP
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Minute}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+pin.Name, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download %s: HTTP %d", pin.Name, resp.StatusCode)
	}
	h := sha256.New()
	var done int64
	buf := make([]byte, 64<<10)
	body := io.LimitReader(resp.Body, pin.Size+1)
	for {
		n, rerr := body.Read(buf)
		if n > 0 {
			if _, err := out.Write(buf[:n]); err != nil {
				return err
			}
			h.Write(buf[:n])
			done += int64(n)
			if progress != nil {
				progress(done, pin.Size)
			}
		}
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return rerr
		}
	}
	if done != pin.Size || hex.EncodeToString(h.Sum(nil)) != pin.SHA256 {
		return fmt.Errorf("%w: %s", ErrChecksum, pin.Name)
	}
	return nil
}

// extract unpacks the pin's Keep files into dir, flat by their base names,
// except that sub-folders below the zip's top folder are kept.
func extract(zf *os.File, pin Pin, dir string) error {
	info, err := zf.Stat()
	if err != nil {
		return err
	}
	zr, err := zip.NewReader(zf, info.Size())
	if err != nil {
		return err
	}
	want := map[string]bool{}
	for _, k := range pin.Keep {
		want[k] = true
	}
	for _, file := range zr.File {
		if !want[file.Name] {
			continue
		}
		delete(want, file.Name)
		rel := file.Name
		if i := strings.IndexByte(rel, '/'); i >= 0 {
			rel = rel[i+1:]
		}
		dst := filepath.Join(dir, filepath.FromSlash(path.Clean(rel)))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if err := writeFile(file, dst); err != nil {
			return err
		}
	}
	if len(want) > 0 {
		return fmt.Errorf("%s: files missing from the zip", pin.Name)
	}
	return nil
}

func writeFile(file *zip.File, dst string) error {
	rc, err := file.Open()
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, io.LimitReader(rc, 256<<20)); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// Ensure returns the path of an adb for this computer: the pinned
// platform-tools from the cache (downloaded once), or on Linux ARM the
// system's adb.
func (f *Fetcher) Ensure(ctx context.Context, progress Progress) (string, error) {
	pin, ok := PlatformTools[runtime.GOOS]
	if !ok || (runtime.GOOS == "linux" && runtime.GOARCH != "amd64") {
		if p, err := exec.LookPath("adb"); err == nil {
			return p, nil
		}
		return "", ErrNoBuildForPlatform
	}
	dir, err := f.Get(ctx, pin, progress)
	if err != nil {
		return "", err
	}
	name := "adb"
	if runtime.GOOS == "windows" {
		name = "adb.exe"
	}
	return filepath.Join(dir, name), nil
}
