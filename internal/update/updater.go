package update

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/devXpro/backpocket/internal/atomicfile"
	"github.com/devXpro/backpocket/internal/layout"
)

// Files in the Backpocket folder.
const (
	stateFile   = "update.json"  // the updater's state
	channelFile = "channel"      // stable | beta
	autoFile    = "auto-install" // on | off
	downloadDir = "update"       // an install's downloads
)

// Timings.
const (
	checkEvery   = 24 * time.Hour
	retryAfter   = time.Hour        // after a failed check
	firstCheck   = 10 * time.Minute // after the start: the boot first
	checkTimeout = 90 * time.Second
	installLimit = 30 * time.Minute // download, checks and swap
)

// Updater checks for and installs new builds. Set the fields, call Load,
// then Run in its own goroutine; call Started once the build is healthy.
type Updater struct {
	Dir      string // /data/backpocket
	API      string // the REST API of the repository; DefaultAPI when empty
	Web      string // the repository's web address, for download links; DefaultWeb when empty
	Client   *http.Client
	Keys     []ed25519.PublicKey
	Current  string        // this build's version
	Model    func() string // the router's model ("" when unknown)
	Now      func() time.Time
	Log      *log.Logger
	Selftest func(bin string) (version string, err error) // runs "bin selftest"
	Syntax   func(script string) error                    // checks the launcher ("sh -n")
	Free     func(dir string) (int64, error)              // bytes free where dir is
	Exit     func()                                       // the new build is in place: exit, the launcher starts it

	mu         sync.Mutex
	settings   Settings
	saved      saved
	activity   string // StateChecking, StateDownloading, StateInstalling, or "" when idle
	downloaded int64
	lastFailed bool // the last check failed: retry sooner
}

// saved is update.json.
type saved struct {
	CheckedAt      time.Time `json:"checked_at,omitzero"`
	Available      *offer    `json:"available,omitempty"`
	Failed         string    `json:"failed,omitempty"`           // why the last check or install failed
	FailedInstall  string    `json:"failed_install,omitempty"`   // a version whose install failed: no auto-install of it
	RolledBackFrom string    `json:"rolled_back_from,omitempty"` // shown until the next check
	Skip           string    `json:"skip,omitempty"`             // a version the launcher rolled back: never offered again
	Last           *Event    `json:"last,omitempty"`
}

// offer is an update on offer and where its assets are.
type offer struct {
	Release
	Assets map[string]string `json:"assets"` // asset name -> download URL
}

// Load reads the settings and the state; leftovers of an install cut short
// are removed.
func (u *Updater) Load() {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.API == "" {
		u.API = DefaultAPI
	}
	if u.Web == "" {
		u.Web = DefaultWeb
	}
	u.settings = Settings{Channel: Stable}
	if b, err := os.ReadFile(filepath.Join(u.Dir, channelFile)); err == nil && strings.TrimSpace(string(b)) == Beta {
		u.settings.Channel = Beta
	}
	if b, err := os.ReadFile(filepath.Join(u.Dir, autoFile)); err == nil && strings.TrimSpace(string(b)) == "on" {
		u.settings.AutoInstall = true
	}
	if b, err := os.ReadFile(filepath.Join(u.Dir, stateFile)); err == nil {
		if err := json.Unmarshal(b, &u.saved); err != nil {
			u.Log.Printf("update: %s unreadable, starting fresh: %v", stateFile, err)
			u.saved = saved{}
		}
	}
	_ = os.RemoveAll(filepath.Join(u.Dir, downloadDir))
}

// Settings returns the owner's choices.
func (u *Updater) Settings() Settings {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.settings
}

// SetSettings changes the channel and auto-install (nil leaves one as it
// is). Another channel drops the update on offer: check again.
func (u *Updater) SetSettings(channel *string, autoInstall *bool) (Settings, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	next := u.settings
	if channel != nil {
		if *channel != Stable && *channel != Beta {
			return u.settings, ErrChannel
		}
		next.Channel = *channel
	}
	if autoInstall != nil {
		next.AutoInstall = *autoInstall
	}
	if next.Channel != u.settings.Channel {
		if err := atomicfile.Write(filepath.Join(u.Dir, channelFile), []byte(next.Channel+"\n"), 0o644); err != nil {
			return u.settings, err
		}
		u.saved.Available, u.saved.Failed = nil, ""
		u.save()
	}
	if next.AutoInstall != u.settings.AutoInstall {
		v := map[bool]string{true: "on\n", false: "off\n"}[next.AutoInstall]
		if err := atomicfile.Write(filepath.Join(u.Dir, autoFile), []byte(v), 0o644); err != nil {
			return u.settings, err
		}
	}
	u.settings = next
	return next, nil
}

// Status returns the updater's state.
func (u *Updater) Status() Status {
	u.mu.Lock()
	defer u.mu.Unlock()
	s := Status{Last: u.saved.Last}
	if !u.saved.CheckedAt.IsZero() {
		s.CheckedAt = u.saved.CheckedAt.UTC().Format(time.RFC3339)
	}
	if u.saved.Available != nil {
		r := u.saved.Available.Release
		s.Available = &r
	}
	switch {
	case u.activity != "":
		s.State = u.activity
		if u.activity == StateDownloading {
			s.Downloaded = u.downloaded
		}
	case u.saved.Failed != "":
		s.State, s.Reason = StateFailed, u.saved.Failed
	case u.saved.RolledBackFrom != "":
		s.State, s.RolledBackFrom = StateRolledBack, u.saved.RolledBackFrom
	case u.saved.Available != nil:
		s.State = StateAvailable
	default:
		s.State = StateIdle
	}
	return s
}

// Check starts a check in the background. During a check it does nothing;
// during an install it answers ErrBusy.
func (u *Updater) Check() error {
	u.mu.Lock()
	defer u.mu.Unlock()
	switch u.activity {
	case StateChecking:
		return nil
	case StateDownloading, StateInstalling:
		return ErrBusy
	}
	u.activity = StateChecking
	go u.runCheck()
	return nil
}

// Install starts the download and install of the update on offer; version,
// when given, must be that update's.
func (u *Updater) Install(version string) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.activity != "" {
		return ErrBusy
	}
	off := u.saved.Available
	switch {
	case off == nil:
		return ErrNoUpdate
	case version != "" && version != off.Version:
		return ErrVersionChanged
	}
	u.activity, u.downloaded = StateDownloading, 0
	go u.runInstall(*off)
	return nil
}

// Run checks once a day, the first time a while after the start, and an
// hour after a failed check, until stop is closed.
func (u *Updater) Run(stop <-chan struct{}) {
	t := time.NewTimer(u.firstWait())
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
		}
		u.mu.Lock()
		busy := u.activity != ""
		if !busy {
			u.activity = StateChecking
		}
		u.mu.Unlock()
		if !busy {
			u.runCheck()
		}
		u.mu.Lock()
		wait := checkEvery
		if busy || u.lastFailed {
			wait = retryAfter
		}
		u.mu.Unlock()
		t.Reset(wait + rand.N(10*time.Minute))
	}
}

func (u *Updater) firstWait() time.Duration {
	u.mu.Lock()
	defer u.mu.Unlock()
	wait := firstCheck + rand.N(10*time.Minute)
	if next := u.saved.CheckedAt.Add(checkEvery).Sub(u.Now()); next > wait {
		wait = next
	}
	return wait
}

func (u *Updater) runCheck() {
	ctx, cancel := context.WithTimeout(context.Background(), checkTimeout)
	defer cancel()
	off, err := u.check(ctx)
	u.mu.Lock()
	u.activity, u.lastFailed = "", err != nil
	auto := false
	if err != nil {
		u.saved.Failed = "check: " + err.Error()
		u.Log.Printf("update: check failed: %v", err)
	} else {
		u.saved.Failed, u.saved.RolledBackFrom = "", ""
		u.saved.CheckedAt, u.saved.Available = u.Now().UTC(), off
		if off != nil {
			u.Log.Printf("update: %s is available (%d bytes)", off.Version, off.Size)
			auto = u.settings.AutoInstall && off.Version != u.saved.FailedInstall
		}
	}
	u.save()
	u.mu.Unlock()
	if auto {
		u.Log.Printf("update: auto-install is on")
		if err := u.Install(off.Version); err != nil {
			u.Log.Printf("update: auto-install: %v", err)
		}
	}
}

// check finds the newest build of the channel and, if it is newer than this
// one, verifies its manifest. nil means nothing to install. Stable reads the
// latest release through its download links, never the API; beta needs the
// API (the only way to see pre-releases) and, when its request limit is
// reached, checks the latest stable release instead.
func (u *Updater) check(ctx context.Context) (*offer, error) {
	u.mu.Lock()
	channel, skip := u.settings.Channel, u.saved.Skip
	u.mu.Unlock()
	if channel != Beta {
		return u.checkLatest(ctx, skip)
	}
	off, err := u.checkReleases(ctx, channel, skip)
	var limited RateLimitError
	if errors.As(err, &limited) {
		u.Log.Printf("update: %v; checking the latest stable release instead", err)
		return u.checkLatest(ctx, skip)
	}
	return off, err
}

// checkLatest reads the manifest of the release GitHub marks as the latest
// (never a pre-release) through the repository's download links: they
// redirect to the release CDN, which is outside the API's request quota.
// Behind a carrier's NAT many routers share one address and its 60 API
// requests an hour. The signature comes from the release the manifest
// names, so a release published in between cannot pair one release's
// manifest with another's signature. No latest release, or one without the
// signature, offers nothing.
func (u *Updater) checkLatest(ctx context.Context, skip string) (*offer, error) {
	body, err := u.get(ctx, u.Web+"/releases/latest/download/"+ManifestAsset, MaxManifest, false)
	if errors.Is(err, errNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var named struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(body, &named); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrManifest, err)
	}
	ver, err := ParseVersion(named.Version)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrManifest, err)
	}
	if !u.wanted(ver, skip) {
		return nil, nil
	}
	assets := map[string]string{}
	for _, name := range []string{BinaryAsset, LauncherAsset, ManifestAsset, SignatureAsset} {
		assets[name] = u.Web + "/releases/download/v" + ver.String() + "/" + name
	}
	sig, err := u.get(ctx, assets[SignatureAsset], MaxSignature, false)
	if errors.Is(err, errNotFound) {
		return nil, nil // an incomplete release is skipped, as on the API path
	}
	if err != nil {
		return nil, err
	}
	m, err := u.verify(body, sig, ver)
	if err != nil {
		return nil, err
	}
	return &offer{Release: Release{Version: m.Version, Size: m.Size(), NotesURL: m.NotesURL, Date: m.Date}, Assets: assets}, nil
}

// checkReleases lists the releases through the API and takes the newest of
// the channel.
func (u *Updater) checkReleases(ctx context.Context, channel, skip string) (*offer, error) {
	list, err := u.releases(ctx)
	if err != nil {
		return nil, err
	}
	rel, ver, ok := Pick(list, channel)
	if !ok || !u.wanted(ver, skip) {
		return nil, nil
	}
	assets := map[string]string{}
	for _, name := range []string{BinaryAsset, LauncherAsset, ManifestAsset, SignatureAsset} {
		a, _ := rel.Asset(name)
		assets[name] = a.URL
	}
	m, err := u.manifest(ctx, assets, ver)
	if err != nil {
		return nil, err
	}
	return &offer{Release: Release{Version: m.Version, Size: m.Size(), NotesURL: m.NotesURL, Date: m.Date, Prerelease: rel.Prerelease},
		Assets: assets}, nil
}

// wanted reports whether ver may be offered: newer than this build (never a
// downgrade) and not a version the launcher rolled back on this router.
func (u *Updater) wanted(ver Version, skip string) bool {
	if cur, err := ParseVersion(u.Current); err == nil && ver.Compare(cur) <= 0 {
		return false
	}
	return ver.String() != skip
}

// manifest downloads and verifies the manifest of version ver and checks
// that it is for this router.
func (u *Updater) manifest(ctx context.Context, assets map[string]string, ver Version) (*Manifest, error) {
	body, err := u.get(ctx, assets[ManifestAsset], MaxManifest, false)
	if err != nil {
		return nil, err
	}
	sig, err := u.get(ctx, assets[SignatureAsset], MaxSignature, false)
	if err != nil {
		return nil, err
	}
	return u.verify(body, sig, ver)
}

// verify checks the signature and the manifest, that it is version ver's,
// and that it runs on this router.
func (u *Updater) verify(body, sig []byte, ver Version) (*Manifest, error) {
	m, err := Verify(body, sig, u.Keys)
	if err != nil {
		return nil, err
	}
	if mv, _ := ParseVersion(m.Version); mv.Compare(ver) != 0 {
		return nil, fmt.Errorf("%w: it is for %s, the release is %s", ErrManifest, m.Version, ver)
	}
	if model := u.Model(); !m.Supports(model) {
		return nil, fmt.Errorf("%s does not run on this router (%q)", m.Version, model)
	}
	return m, nil
}

func (u *Updater) runInstall(off offer) {
	err := u.install(off)
	if err == nil {
		u.Log.Printf("update: %s is in place; restarting into it", off.Version)
		u.Exit() // the launcher starts the new build; it confirms the update once healthy
		return
	}
	_ = os.RemoveAll(filepath.Join(u.Dir, downloadDir))
	u.Log.Printf("update: install of %s failed: %v", off.Version, err)
	u.mu.Lock()
	defer u.mu.Unlock()
	u.activity = ""
	u.saved.Failed, u.saved.FailedInstall = "install: "+err.Error(), off.Version
	u.saved.Last = &Event{Kind: EventFailed, Version: off.Version, From: u.Current, Reason: err.Error(), At: u.Now().UTC().Format(time.RFC3339)}
	u.save()
}

// install downloads the build, checks the signature, every file's size and
// sha256, runs the new binary's self-test and the launcher's syntax check,
// and swaps the build in.
func (u *Updater) install(off offer) error {
	ctx, cancel := context.WithTimeout(context.Background(), installLimit)
	defer cancel()
	ver, err := ParseVersion(off.Version)
	if err != nil {
		return err
	}
	m, err := u.manifest(ctx, off.Assets, ver)
	if err != nil {
		return err
	}
	if free, err := u.free(); err == nil && free < m.Size()+1<<20 {
		return fmt.Errorf("not enough space: %d MB free, %d MB needed", free>>20, (m.Size()+1<<20)>>20)
	}
	dir := filepath.Join(u.Dir, downloadDir)
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	for _, name := range []string{BinaryAsset, LauncherAsset} {
		f, _ := m.File(name)
		if err := u.download(ctx, off.Assets[name], filepath.Join(dir, name), f); err != nil {
			return err
		}
	}
	u.mu.Lock()
	u.activity = StateInstalling
	u.mu.Unlock()
	bin, launcher := filepath.Join(dir, BinaryAsset), filepath.Join(dir, LauncherAsset)
	for _, p := range []string{bin, launcher} {
		if err := os.Chmod(p, 0o755); err != nil {
			return err
		}
	}
	got, err := u.Selftest(bin)
	switch {
	case err != nil:
		return fmt.Errorf("the new build does not run on this router: %w", err)
	case got != m.Version:
		return fmt.Errorf("the new build says it is %q, the manifest %q", got, m.Version)
	}
	if err := u.Syntax(launcher); err != nil {
		return fmt.Errorf("the new launcher does not parse: %w", err)
	}
	return Swap(u.Dir, bin, launcher, "from="+u.Current+" to="+m.Version)
}

// download fetches one file into path, checking its size and sha256 against
// the manifest as it goes; path appears only when both match.
func (u *Updater) download(ctx context.Context, url, path string, f File) error {
	resp, err := u.do(ctx, url, false)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	part := path + ".part"
	out, err := os.OpenFile(part, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	chk := NewChecker(f)
	_, err = io.Copy(io.MultiWriter(chk, out, progress{u}), resp.Body)
	if err == nil {
		err = chk.Done()
	}
	if err == nil {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(part)
		return fmt.Errorf("download %s: %w", f.Name, err)
	}
	return os.Rename(part, path)
}

// progress counts downloaded bytes for the status.
type progress struct{ u *Updater }

func (p progress) Write(b []byte) (int, error) {
	p.u.mu.Lock()
	p.u.downloaded += int64(len(b))
	p.u.mu.Unlock()
	return len(b), nil
}

// Started takes in what happened before this start; call it once the build
// is healthy. A pending update is confirmed (this is the new build: the
// launcher no longer rolls it back) or recorded as failed (an older build
// runs), and the launcher's notes, a rollback or a crash-guard stop, become
// what the page shows.
func (u *Updater) Started() {
	u.mu.Lock()
	defer u.mu.Unlock()
	now := u.Now().UTC().Format(time.RFC3339)
	if note, ok := u.takeNote(layout.PendingUpdate); ok {
		if note["to"] == u.Current {
			u.Log.Printf("update: %s confirmed (from %s)", u.Current, note["from"])
			u.saved.Last = &Event{Kind: EventInstalled, Version: u.Current, From: note["from"], At: now}
			u.saved.Failed = ""
		} else {
			u.saved.Last = &Event{Kind: EventFailed, Version: note["to"], From: note["from"], At: now,
				Reason: "the update did not finish; " + u.Current + " runs"}
		}
	}
	if note, ok := u.takeNote(layout.RolledBack); ok {
		u.Log.Printf("update: the launcher rolled %s back to %s", note["to"], u.Current)
		u.saved.RolledBackFrom, u.saved.Skip = note["to"], note["to"]
		u.saved.Last = &Event{Kind: EventRolledBack, Version: note["to"], From: u.Current, At: noteTime(note, now),
			Reason: "it failed to start 5 times (last exit code " + note["code"] + ")"}
	}
	if note, ok := u.takeNote(layout.Stopped); ok {
		u.saved.Last = &Event{Kind: EventStopped, At: noteTime(note, now),
			Reason: "it exited 5 times within 2 minutes (last exit code " + note["code"] + ") and stayed off until the router restarted"}
	}
	if a := u.saved.Available; a != nil {
		if v, err := ParseVersion(a.Version); err != nil || a.Version == u.saved.Skip {
			u.saved.Available = nil
		} else if cur, err := ParseVersion(u.Current); err == nil && v.Compare(cur) <= 0 {
			u.saved.Available = nil
		}
	}
	u.save()
}

// takeNote reads and removes one of the launcher's notes: "key=value ...".
func (u *Updater) takeNote(name string) (map[string]string, bool) {
	path := filepath.Join(u.Dir, name)
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	_ = os.Remove(path)
	note := map[string]string{}
	for _, field := range strings.Fields(string(b)) {
		if k, v, ok := strings.Cut(field, "="); ok {
			note[k] = v
		}
	}
	return note, true
}

func noteTime(note map[string]string, fallback string) string {
	if s, err := strconv.ParseInt(note["at"], 10, 64); err == nil && s > 0 {
		return time.Unix(s, 0).UTC().Format(time.RFC3339)
	}
	return fallback
}

func (u *Updater) save() {
	b, err := json.Marshal(u.saved)
	if err == nil {
		err = atomicfile.Write(filepath.Join(u.Dir, stateFile), append(b, '\n'), 0o600)
	}
	if err != nil {
		u.Log.Printf("update: save %s: %v", stateFile, err)
	}
}

// RequireHTTPS refuses redirects to plain http. Signatures and checksums
// make a download safe anyway; this keeps it private too.
func RequireHTTPS(req *http.Request, via []*http.Request) error {
	if req.URL.Scheme != "https" {
		return errors.New("refusing a redirect to " + req.URL.Scheme)
	}
	if len(via) >= 10 {
		return errors.New("too many redirects")
	}
	return nil
}

func (u *Updater) free() (int64, error) {
	if u.Free == nil {
		return 0, errors.New("unknown")
	}
	return u.Free(u.Dir)
}
