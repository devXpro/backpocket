package update

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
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

// ConfirmAfter is how long a new build must run healthy before its update is
// confirmed. Until then the launcher rolls it back if it keeps failing, and
// no other update can start.
const ConfirmAfter = 5 * time.Minute

// Updater checks for and installs new builds. Set the fields, call Load,
// then Run in its own goroutine; call Started once the build is healthy, and
// Confirm once it has run healthy for ConfirmAfter.
//
// The launcher is not updated over the air: a release whose start.sh differs
// from the installed one is offered as needing Backpocket Setup, which places
// the launcher; only the binary is swapped here.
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
	Free     func(dir string) (int64, error)              // bytes free where dir is
	Exit     func()                                       // the new build is in place: exit, the launcher starts it

	mu         sync.Mutex
	settings   Settings
	saved      saved
	activity   string            // StateChecking, StateDownloading, StateInstalling, or "" when idle
	pending    map[string]string // pending-update ("from", "to"): an update not confirmed yet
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
	u.pending = nil
	if b, err := os.ReadFile(filepath.Join(u.Dir, layout.PendingUpdate)); err == nil {
		u.pending = parseNote(b)
	}
	if a := u.saved.Available; a != nil && !u.offerable(a.Version) {
		u.saved.Available = nil // this build or an older one, or one rolled back here: never offered
		u.save()
	}
	_ = os.RemoveAll(filepath.Join(u.Dir, downloadDir))
}

// offerable reports whether version may be installed over this build.
func (u *Updater) offerable(version string) bool {
	v, err := ParseVersion(version)
	return err == nil && u.wanted(v, u.saved.Skip)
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
	case u.pending != nil: // the new build runs but is not confirmed yet
		s.State = StateInstalling
	case u.saved.Failed != "":
		s.State, s.Reason = StateFailed, u.saved.Failed
	case u.saved.RolledBackFrom != "":
		s.State, s.RolledBackFrom = StateRolledBack, u.saved.RolledBackFrom
	case u.saved.Available != nil && u.saved.Available.NeedsSetup:
		s.State, s.Reason = StateNeedsSetup, ErrNeedsSetup.Error()
	case u.saved.Available != nil:
		s.State = StateAvailable
	default:
		s.State = StateIdle
	}
	return s
}

// Check starts a check in the background. During a check it does nothing;
// during an install, and until an update is confirmed, it answers ErrBusy.
func (u *Updater) Check() error {
	u.mu.Lock()
	defer u.mu.Unlock()
	switch {
	case u.activity == StateChecking:
		return nil
	case u.activity != "", u.pending != nil:
		return ErrBusy
	}
	u.activity = StateChecking
	go u.runCheck()
	return nil
}

// Install starts the download and install of the update on offer; version,
// when given, must be that update's. It refuses while another install runs
// or the last one is not confirmed (its .prev is the only good build), an
// offer that is not newer than this build or was rolled back here, and one
// that needs Backpocket Setup.
func (u *Updater) Install(version string) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.activity != "" || u.pending != nil {
		return ErrBusy
	}
	off := u.saved.Available
	switch {
	case off == nil || !u.offerable(off.Version):
		return ErrNoUpdate
	case version != "" && version != off.Version:
		return ErrVersionChanged
	case off.NeedsSetup:
		return ErrNeedsSetup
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
		busy := u.activity != "" || u.pending != nil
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
			auto = u.settings.AutoInstall && off.Version != u.saved.FailedInstall && !off.NeedsSetup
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
// reached, checks the latest stable release instead. That path cannot see a
// pre-release: when it offers nothing, a beta found before stays on offer.
func (u *Updater) check(ctx context.Context) (*offer, error) {
	u.mu.Lock()
	channel, skip, prev := u.settings.Channel, u.saved.Skip, u.saved.Available
	u.mu.Unlock()
	if channel != Beta {
		return u.checkLatest(ctx, channel, skip)
	}
	off, err := u.checkReleases(ctx, channel, skip)
	var limited RateLimitError
	if errors.As(err, &limited) {
		u.Log.Printf("update: %v; checking the latest stable release instead", err)
		off, err = u.checkLatest(ctx, channel, skip)
		if err == nil && off == nil && prev != nil {
			if v, perr := ParseVersion(prev.Version); perr == nil && u.wanted(v, skip) {
				return prev, nil
			}
		}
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
func (u *Updater) checkLatest(ctx context.Context, channel, skip string) (*offer, error) {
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
	m, err := u.verify(body, sig, ver, channel)
	if err != nil {
		return nil, err
	}
	return u.offer(m, false, assets), nil
}

// offer is the update on offer for a verified manifest. Only the binary is
// downloaded: a release whose launcher differs from the installed one
// needs Backpocket Setup.
func (u *Updater) offer(m *Manifest, prerelease bool, assets map[string]string) *offer {
	r := Release{Version: m.Version, NotesURL: m.NotesURL, Date: m.Date, Prerelease: prerelease, NeedsSetup: !u.sameLauncher(m)}
	if f, ok := m.File(BinaryAsset); ok {
		r.Size = f.Size
	}
	return &offer{Release: r, Assets: assets}
}

// sameLauncher reports whether the release's start.sh is the one installed.
func (u *Updater) sameLauncher(m *Manifest) bool {
	f, ok := m.File(LauncherAsset)
	if !ok {
		return false
	}
	b, err := os.ReadFile(filepath.Join(u.Dir, layout.Launcher))
	if err != nil {
		return false
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]) == f.SHA256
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
	m, err := u.manifest(ctx, assets, ver, channel)
	if err != nil {
		return nil, err
	}
	return u.offer(m, rel.Prerelease, assets), nil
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
// that it is for this router and this channel.
func (u *Updater) manifest(ctx context.Context, assets map[string]string, ver Version, channel string) (*Manifest, error) {
	body, err := u.get(ctx, assets[ManifestAsset], MaxManifest, false)
	if err != nil {
		return nil, err
	}
	sig, err := u.get(ctx, assets[SignatureAsset], MaxSignature, false)
	if err != nil {
		return nil, err
	}
	return u.verify(body, sig, ver, channel)
}

// verify checks the signature and the manifest, that it is version ver's,
// that it runs on this router, and that a stable router gets a build signed
// as stable (a beta router takes both).
func (u *Updater) verify(body, sig []byte, ver Version, channel string) (*Manifest, error) {
	m, err := Verify(body, sig, u.Keys)
	if err != nil {
		return nil, err
	}
	if mv, _ := ParseVersion(m.Version); mv.Compare(ver) != 0 {
		return nil, fmt.Errorf("%w: it is for %s, the release is %s", ErrManifest, m.Version, ver)
	}
	if channel != Beta && m.Channel != Stable {
		return nil, fmt.Errorf("%w: %s is a %s build, and this router takes only stable ones", ErrManifest, m.Version, m.Channel)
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
		u.mu.Lock()
		u.saved.Available = nil // the new build must never offer itself
		u.save()
		u.mu.Unlock()
		u.Exit() // the launcher starts the new build; it confirms the update after ConfirmAfter healthy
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

// install downloads the binary, checks the signature, the channel, that the
// launcher is the installed one, the binary's size and sha256, runs its
// self-test, and swaps it in.
func (u *Updater) install(off offer) error {
	ctx, cancel := context.WithTimeout(context.Background(), installLimit)
	defer cancel()
	ver, err := ParseVersion(off.Version)
	if err != nil {
		return err
	}
	u.mu.Lock()
	channel := u.settings.Channel
	u.mu.Unlock()
	m, err := u.manifest(ctx, off.Assets, ver, channel)
	if err != nil {
		return err
	}
	if !u.sameLauncher(m) {
		return ErrNeedsSetup
	}
	f, _ := m.File(BinaryAsset)
	if free, err := u.free(); err == nil && free < f.Size+1<<20 {
		return fmt.Errorf("not enough space: %d MB free, %d MB needed", free>>20, (f.Size+1<<20)>>20)
	}
	dir := filepath.Join(u.Dir, downloadDir)
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	bin := filepath.Join(dir, BinaryAsset)
	if err := u.download(ctx, off.Assets[BinaryAsset], bin, f); err != nil {
		return err
	}
	u.mu.Lock()
	u.activity = StateInstalling
	u.mu.Unlock()
	if err := os.Chmod(bin, 0o755); err != nil {
		return err
	}
	got, err := u.Selftest(bin)
	switch {
	case err != nil:
		return fmt.Errorf("the new build does not run on this router: %w", err)
	case got != m.Version:
		return fmt.Errorf("the new build says it is %q, the manifest %q", got, m.Version)
	}
	return Swap(u.Dir, bin, "from="+u.Current+" to="+m.Version)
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
// is healthy. The launcher's notes, a rollback or a crash-guard stop, become
// what the page shows. A pending update for another version than this one
// (an install cut short before the binary moved) is recorded as failed and
// cleared; one for this version waits for Confirm.
func (u *Updater) Started() {
	u.mu.Lock()
	defer u.mu.Unlock()
	now := u.Now().UTC().Format(time.RFC3339)
	if u.pending != nil && u.pending["to"] != u.Current {
		u.saved.Last = &Event{Kind: EventFailed, Version: u.pending["to"], From: u.pending["from"], At: now,
			Reason: "the update did not finish; " + u.Current + " runs"}
		u.clearPending()
	}
	if note, ok := u.takeNote(layout.RolledBack); ok {
		u.Log.Printf("update: the launcher rolled %s back to %s", note["to"], u.Current)
		u.saved.RolledBackFrom, u.saved.Skip = note["to"], note["to"]
		reason := "it failed to start 5 times" // the last one hung until a restart ("tries=5")
		switch {
		case note["boots"] != "":
			reason = "it did not get healthy in " + note["boots"] + " boots in a row"
		case note["code"] != "":
			reason += " (last exit code " + note["code"] + ")"
		}
		u.saved.Last = &Event{Kind: EventRolledBack, Version: note["to"], From: u.Current, At: noteTime(note, now), Reason: reason}
	}
	if note, ok := u.takeNote(layout.Stopped); ok {
		u.saved.Last = &Event{Kind: EventStopped, At: noteTime(note, now),
			Reason: "it kept failing (last exit code " + note["code"] + ") and stayed off until the router restarted"}
	}
	if a := u.saved.Available; a != nil && !u.offerable(a.Version) {
		u.saved.Available = nil
	}
	u.save()
}

// Confirm ends an update: call it once the new build has run healthy for
// ConfirmAfter without a break. From then on the launcher no longer rolls it
// back, and updates can be checked and installed again.
func (u *Updater) Confirm() {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.pending == nil || u.pending["to"] != u.Current {
		return
	}
	u.Log.Printf("update: %s confirmed (from %s) after %s healthy", u.Current, u.pending["from"], ConfirmAfter)
	u.saved.Last = &Event{Kind: EventInstalled, Version: u.Current, From: u.pending["from"], At: u.Now().UTC().Format(time.RFC3339)}
	u.saved.Failed = ""
	u.clearPending()
	u.save()
}

// clearPending forgets the pending update, here and for the launcher.
func (u *Updater) clearPending() {
	_ = os.Remove(filepath.Join(u.Dir, layout.PendingUpdate))
	_ = os.Remove(filepath.Join(u.Dir, layout.PendingFails))
	u.pending = nil
}

// takeNote reads and removes one of the launcher's notes.
func (u *Updater) takeNote(name string) (map[string]string, bool) {
	path := filepath.Join(u.Dir, name)
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	_ = os.Remove(path)
	return parseNote(b), true
}

// parseNote reads "key=value key=value ...".
func parseNote(b []byte) map[string]string {
	note := map[string]string{}
	for _, field := range strings.Fields(string(b)) {
		if k, v, ok := strings.Cut(field, "="); ok {
			note[k] = v
		}
	}
	return note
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
