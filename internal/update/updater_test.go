package update

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devXpro/backpocket/internal/layout"
)

// github is a fake GitHub over TLS, with the routes the updater uses:
//
//	/repos/devXpro/backpocket/releases              the REST API's release list (beta)
//	/devXpro/backpocket/releases/latest/download/X  redirects to the latest release's X (stable)
//	/devXpro/backpocket/releases/download/<tag>/X   redirects to the CDN
//	/objects/<tag>/X                                the CDN
//
// "Latest" is the newest published release that is not a pre-release, as
// GitHub marks it by default.
type github struct {
	t        *testing.T
	srv      *httptest.Server
	mu       sync.Mutex
	releases []GitHubRelease   // newest first
	files    map[string][]byte // "<tag>/<asset>" -> content
	served   []string          // "<tag>/<asset>" the CDN served
	hits     []string          // the paths asked for, except the CDN's
	limited  bool              // answer the API with the rate limit
	broken   bool              // answer the API with a 500
	plain    string            // when set, the latest links redirect to this plain-http origin
}

const (
	apiPath = "/repos/devXpro/backpocket/releases"
	webPath = "/devXpro/backpocket/releases/"
)

func newGitHub(t *testing.T) *github {
	g := &github{t: t, files: map[string][]byte{}}
	g.srv = httptest.NewTLSServer(http.HandlerFunc(g.serve))
	t.Cleanup(g.srv.Close)
	return g
}

func (g *github) serve(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	p := r.URL.Path
	if !strings.HasPrefix(p, "/objects/") {
		g.hits = append(g.hits, p)
	}
	switch {
	case p == apiPath:
		if r.Header.Get("User-Agent") == "" || r.URL.Query().Get("per_page") == "" {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if g.limited {
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", "1798106400")
			http.Error(w, `{"message":"API rate limit exceeded"}`, http.StatusForbidden)
			return
		}
		if g.broken {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(g.releases)
	case strings.HasPrefix(p, webPath+"latest/download/"):
		i := slices.IndexFunc(g.releases, func(r GitHubRelease) bool { return !r.Prerelease && !r.Draft })
		if i < 0 {
			http.NotFound(w, r)
			return
		}
		to := webPath + "download/" + g.releases[i].Tag + "/" + strings.TrimPrefix(p, webPath+"latest/download/")
		http.Redirect(w, r, g.plain+to, http.StatusFound)
	case strings.HasPrefix(p, webPath+"download/"):
		http.Redirect(w, r, "/objects/"+strings.TrimPrefix(p, webPath+"download/"), http.StatusFound)
	case strings.HasPrefix(p, "/objects/"):
		key := strings.TrimPrefix(p, "/objects/")
		b, ok := g.files[key]
		if !ok {
			http.NotFound(w, r)
			return
		}
		g.served = append(g.served, key)
		_, _ = w.Write(b)
	default:
		http.NotFound(w, r)
	}
}

// publish adds a release with its four assets.
func (g *github) publish(r release, pre bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	tag := "v" + r.version
	rel := GitHubRelease{Tag: tag, Prerelease: pre, HTMLURL: "https://github.com/devXpro/backpocket/releases/tag/" + tag}
	for name, b := range map[string][]byte{BinaryAsset: r.binary, LauncherAsset: r.launcher, ManifestAsset: r.manifest, SignatureAsset: r.sig} {
		g.files[tag+"/"+name] = b
		rel.Assets = append(rel.Assets, Asset{Name: name, Size: int64(len(b)), URL: g.srv.URL + webPath + "download/" + tag + "/" + name})
	}
	g.releases = append([]GitHubRelease{rel}, g.releases...)
}

func (g *github) assetsServed() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.served)
}

// apiHits counts the requests to the REST API.
func (g *github) apiHits() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := 0
	for _, p := range g.hits {
		if p == apiPath {
			n++
		}
	}
	return n
}

// asked returns the paths asked for, except the CDN's.
func (g *github) asked() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.hits)
}

// reset forgets what was asked and served.
func (g *github) reset() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.served, g.hits = nil, nil
}

// router is the Backpocket folder of a router running 1.0.0, and its updater.
type router struct {
	t     *testing.T
	dir   string
	u     *Updater
	exits chan struct{}
	logs  *bytes.Buffer
	free  int64
}

var testNow = time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

func newRouter(t *testing.T, g *github, key ed25519.PrivateKey, current string) *router {
	t.Helper()
	r := &router{t: t, dir: t.TempDir(), exits: make(chan struct{}, 1), logs: &bytes.Buffer{}, free: 1 << 30}
	put(t, filepath.Join(r.dir, layout.Binary), "binary "+current)
	put(t, filepath.Join(r.dir, layout.Launcher), testLauncher)
	client := g.srv.Client()
	client.CheckRedirect = RequireHTTPS
	r.u = r.updater(g, key, current, client)
	return r
}

func (r *router) updater(g *github, key ed25519.PrivateKey, current string, client *http.Client) *Updater {
	u := &Updater{
		Dir: r.dir, API: g.srv.URL + "/repos/devXpro/backpocket", Web: g.srv.URL + "/devXpro/backpocket",
		Client: client, Keys: []ed25519.PublicKey{pub(key)},
		Current: current, Model: func() string { return "MU5250" }, Now: func() time.Time { return testNow },
		Log: log.New(r.logs, "", 0),
		Selftest: func(bin string) (string, error) { // the real one asks the binary; the fake reads "binary <version>"
			b, err := os.ReadFile(bin)
			if err != nil || !bytes.HasPrefix(b, []byte("binary ")) {
				return "", errors.New("exec format error")
			}
			return strings.TrimPrefix(string(b), "binary "), nil
		},
		Free: func(string) (int64, error) { return r.free, nil },
		Exit: func() { r.exits <- struct{}{} },
	}
	u.Load()
	return u
}

// settle waits until the updater is idle again (or has handed over to the new build).
func (r *router) settle() Status {
	r.t.Helper()
	for range 500 {
		s := r.u.Status()
		if s.State != StateChecking && s.State != StateDownloading && s.State != StateInstalling {
			return s
		}
		select {
		case <-r.exits:
			return s
		case <-time.After(5 * time.Millisecond):
		}
	}
	r.t.Fatalf("the updater did not settle: %+v", r.u.Status())
	return Status{}
}

// waitState waits until the updater reaches state.
func (r *router) waitState(state string) Status {
	r.t.Helper()
	for range 1000 {
		if s := r.u.Status(); s.State == state {
			return s
		}
		time.Sleep(5 * time.Millisecond)
	}
	r.t.Fatalf("the updater never got to %s: %+v", state, r.u.Status())
	return Status{}
}

func (r *router) check() Status {
	r.t.Helper()
	if err := r.u.Check(); err != nil {
		r.t.Fatal(err)
	}
	return r.settle()
}

func (r *router) file(name string) string { return content(r.t, filepath.Join(r.dir, name)) }

func TestCheckOffersTheChannelsNewestAndDownloadsNothingBig(t *testing.T) {
	key := newKey(t)
	g := newGitHub(t)
	g.publish(makeRelease(t, key, "1.0.1", nil), false)
	beta := makeRelease(t, key, "1.1.0-beta.1", func(m *Manifest) { m.Channel = Beta })
	g.publish(beta, true)
	r := newRouter(t, g, key, "1.0.0")

	s := r.check()
	if s.State != StateAvailable || s.Available.Version != "1.0.1" || s.Available.Prerelease || s.CheckedAt != "2026-12-24T10:00:00Z" ||
		s.Available.NotesURL != "https://github.com/devXpro/backpocket/releases/tag/v1.0.1" || s.Available.Size != int64(len("binary 1.0.1")) {
		t.Fatalf("stable: %+v %+v", s, s.Available)
	}
	for _, path := range g.assetsServed() {
		if !strings.HasSuffix(path, ManifestAsset) && !strings.HasSuffix(path, SignatureAsset) {
			t.Errorf("a check downloaded %s: only Install may (paid data)", path)
		}
	}
	if g.apiHits() != 0 {
		t.Errorf("stable asked the API %d times", g.apiHits())
	}
	beta2 := Beta
	if _, err := r.u.SetSettings(&beta2, nil); err != nil {
		t.Fatal(err)
	}
	if s := r.u.Status(); s.State != StateIdle || s.Available != nil {
		t.Errorf("another channel must drop the offer: %+v", s)
	}
	if s := r.check(); s.State != StateAvailable || s.Available.Version != "1.1.0-beta.1" || !s.Available.Prerelease || g.apiHits() != 1 {
		t.Errorf("beta: %+v, %d API requests", s, g.apiHits())
	}
	// Already on the newest, or newer (a beta on stable): nothing, never a downgrade.
	for _, current := range []string{"1.1.0-beta.1", "1.2.0"} {
		r2 := newRouter(t, g, key, current)
		if s := r2.check(); s.State != StateIdle || s.Available != nil {
			t.Errorf("on %s: %+v", current, s)
		}
	}
}

func TestInstallSwapsTheBuildAndTheNextStartConfirmsIt(t *testing.T) {
	key := newKey(t)
	g := newGitHub(t)
	rel := makeRelease(t, key, "1.0.1", nil)
	g.publish(rel, false)
	r := newRouter(t, g, key, "1.0.0")
	r.check()
	if err := r.u.Install("1.0.1"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-r.exits:
	case <-time.After(5 * time.Second):
		t.Fatalf("no restart into the new build: %+v\n%s", r.u.Status(), r.logs)
	}
	if s := r.u.Status(); s.State != StateInstalling {
		t.Errorf("until the restart the state is installing: %+v", s)
	}
	// Only the binary moves; the launcher is Setup's.
	for name, want := range map[string]string{
		layout.Binary: string(rel.binary), layout.Binary + ".prev": "binary 1.0.0",
		layout.Launcher: testLauncher, layout.Launcher + ".prev": "<none>",
		layout.PendingUpdate: "from=1.0.0 to=1.0.1\n",
	} {
		if got := r.file(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	if entries, _ := os.ReadDir(filepath.Join(r.dir, "update")); len(entries) != 0 {
		t.Errorf("downloads left: %v", entries)
	}
	if slices.Contains(g.assetsServed(), "v1.0.1/"+LauncherAsset) {
		t.Error("the launcher must not be downloaded")
	}

	// The launcher starts 1.0.1. Healthy is not enough: the update waits for ConfirmAfter of healthy uptime.
	next := r.updater(g, key, "1.0.1", r.u.Client)
	next.Started()
	if s := next.Status(); s.State != StateInstalling || s.Available != nil {
		t.Errorf("1.0.1 before its confirmation: %+v", s)
	}
	if r.file(layout.PendingUpdate) == "<none>" {
		t.Error("pending-update must stay until the confirmation")
	}
	next.Confirm()
	s := next.Status()
	if s.State != StateIdle || s.Last == nil || *s.Last != (Event{Kind: EventInstalled, Version: "1.0.1", From: "1.0.0", At: "2026-12-24T10:00:00Z"}) {
		t.Errorf("after the confirmation: %+v %+v", s, s.Last)
	}
	if r.file(layout.PendingUpdate) != "<none>" || r.file(layout.Binary+".prev") != "binary 1.0.0" {
		t.Error("the confirmation removes pending-update and keeps .prev")
	}
	if err := next.Install(""); !errors.Is(err, ErrNoUpdate) {
		t.Errorf("install with nothing on offer: %v", err)
	}
}

// Review finding 1: a new build offered itself before its confirmation, and
// installing it replaced the good .prev with itself.
func TestANewBuildNeverOffersItselfOrInstallsBeforeItsConfirmation(t *testing.T) {
	key := newKey(t)
	g := newGitHub(t)
	g.publish(makeRelease(t, key, "1.0.1", nil), false)
	r := newRouter(t, g, key, "1.0.0")
	r.check() // update.json now offers 1.0.1
	// The swap as an install leaves it, but with update.json still offering 1.0.1, as an older build left it.
	put(t, filepath.Join(r.dir, layout.Binary+".prev"), "binary 1.0.0")
	put(t, filepath.Join(r.dir, layout.Binary), "binary 1.0.1")
	put(t, filepath.Join(r.dir, layout.PendingUpdate), "from=1.0.0 to=1.0.1\n")

	next := r.updater(g, key, "1.0.1", r.u.Client)
	if s := next.Status(); s.State != StateInstalling || s.Available != nil {
		t.Fatalf("the new build offers: %+v %+v", s, s.Available)
	}
	if b, _ := os.ReadFile(filepath.Join(r.dir, "update.json")); strings.Contains(string(b), `"available"`) {
		t.Errorf("the stale offer must leave update.json: %s", b)
	}
	if err := next.Install(""); !errors.Is(err, ErrBusy) {
		t.Errorf("install before the confirmation: %v", err)
	}
	if err := next.Check(); !errors.Is(err, ErrBusy) {
		t.Errorf("check before the confirmation: %v", err)
	}
	// Even an offer that slipped in is refused when it is not newer, or was rolled back here.
	next.Confirm()
	for _, v := range []string{"1.0.0", "1.0.1"} {
		next.mu.Lock()
		next.saved.Available = &offer{Release: Release{Version: v}}
		next.mu.Unlock()
		if err := next.Install(""); !errors.Is(err, ErrNoUpdate) {
			t.Errorf("an offer of %s on 1.0.1: %v", v, err)
		}
	}
	next.mu.Lock()
	next.saved.Available, next.saved.Skip = &offer{Release: Release{Version: "1.0.2"}}, "1.0.2"
	next.mu.Unlock()
	if err := next.Install(""); !errors.Is(err, ErrNoUpdate) {
		t.Errorf("an offer of a rolled-back version: %v", err)
	}
	if r.file(layout.Binary+".prev") != "binary 1.0.0" {
		t.Error("the good .prev was touched")
	}
	// A skipped version left in update.json is dropped at the start, too.
	put(t, filepath.Join(r.dir, "update.json"), `{"available":{"version":"1.0.2","size":1,"notes_url":"https://x","prerelease":false,"assets":{}},"skip":"1.0.2"}`)
	if s := r.updater(g, key, "1.0.1", r.u.Client).Status(); s.Available != nil {
		t.Errorf("a rolled-back version offered at the start: %+v", s)
	}
}

// Review finding 3: the launcher is never updated over the air.
func TestALauncherChangeNeedsSetup(t *testing.T) {
	key := newKey(t)
	g := newGitHub(t)
	g.publish(makeReleaseWith(t, key, "1.0.1", "#!/bin/sh\n# launcher v3\n", nil), false)
	r := newRouter(t, g, key, "1.0.0")
	on := true
	if _, err := r.u.SetSettings(nil, &on); err != nil { // auto-install must not take it either
		t.Fatal(err)
	}
	s := r.check()
	if s.State != StateNeedsSetup || s.Available == nil || !s.Available.NeedsSetup || s.Reason != "this update needs Backpocket Setup" {
		t.Fatalf("a launcher change: %+v %+v", s, s.Available)
	}
	if err := r.u.Install("1.0.1"); !errors.Is(err, ErrNeedsSetup) {
		t.Errorf("install: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	if len(r.exits) != 0 || r.file(layout.Binary) != "binary 1.0.0" || slices.Contains(g.assetsServed(), "v1.0.1/"+BinaryAsset) {
		t.Errorf("something was downloaded or installed: %q", g.assetsServed())
	}
	// Setup placed the new launcher: the same release now installs over the air (auto-install is on).
	put(t, filepath.Join(r.dir, layout.Launcher), "#!/bin/sh\n# launcher v3\n")
	if err := r.u.Check(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-r.exits:
	case <-time.After(5 * time.Second):
		t.Fatalf("after Setup placed the launcher: %+v\n%s", r.u.Status(), r.logs)
	}
	if r.file(layout.Binary) != "binary 1.0.1" || r.file(layout.Launcher) != "#!/bin/sh\n# launcher v3\n" {
		t.Errorf("binary %q, launcher %q", r.file(layout.Binary), r.file(layout.Launcher))
	}
}

// Review finding 12: the manifest's channel is checked.
func TestStableTakesOnlyStableBuilds(t *testing.T) {
	key := newKey(t)
	g := newGitHub(t)
	// A beta build released without the pre-release flag (a promotion by flipping the flag) is GitHub's "latest".
	g.publish(makeRelease(t, key, "1.1.0-beta.2", func(m *Manifest) { m.Channel = Beta }), false)
	r := newRouter(t, g, key, "1.0.0")
	if s := r.check(); s.State != StateFailed || !strings.Contains(s.Reason, "takes only stable") || s.Available != nil {
		t.Errorf("stable router, beta build: %+v", s)
	}
	r2 := newRouter(t, g, key, "1.0.0")
	beta := Beta
	if _, err := r2.u.SetSettings(&beta, nil); err != nil {
		t.Fatal(err)
	}
	if s := r2.check(); s.State != StateAvailable || s.Available.Version != "1.1.0-beta.2" {
		t.Errorf("beta router, beta build: %+v", s)
	}
}

func TestInstallRefusesABadBuild(t *testing.T) {
	key := newKey(t)
	for name, c := range map[string]struct {
		edit   func(g *github, r *router)
		reason string
	}{
		"tampered binary": {func(g *github, r *router) { g.files["v1.0.1/"+BinaryAsset] = []byte("binary 1.0.X") }, "sha256"},
		"longer binary":   {func(g *github, r *router) { g.files["v1.0.1/"+BinaryAsset] = []byte("binary 1.0.1 and more") }, "larger"},
		"shorter binary":  {func(g *github, r *router) { g.files["v1.0.1/"+BinaryAsset] = []byte("binary") }, "bytes"},
		"does not run": {func(g *github, r *router) {
			r.u.Selftest = func(string) (string, error) { return "", errors.New("exec format error") }
		}, "does not run on this router"},
		"says another version": {func(g *github, r *router) {
			r.u.Selftest = func(string) (string, error) { return "1.0.0", nil }
		}, "says it is"},
		"launcher changed since the check": {func(g *github, r *router) {
			put(t, filepath.Join(r.dir, layout.Launcher), "#!/bin/sh\n# by hand\n")
		}, "needs Backpocket Setup"},
		"no space":      {func(g *github, r *router) { r.free = 100 }, "not enough space"},
		"manifest gone": {func(g *github, r *router) { delete(g.files, "v1.0.1/"+ManifestAsset) }, "404"},
	} {
		g := newGitHub(t)
		g.publish(makeRelease(t, key, "1.0.1", nil), false)
		r := newRouter(t, g, key, "1.0.0")
		r.check()
		c.edit(g, r)
		if err := r.u.Install(""); err != nil {
			t.Fatal(err)
		}
		s := r.settle()
		if s.State != StateFailed || !strings.Contains(s.Reason, c.reason) || s.Last == nil || s.Last.Kind != EventFailed {
			t.Errorf("%s: %+v (want a reason with %q)", name, s, c.reason)
		}
		if r.file(layout.Binary) != "binary 1.0.0" || r.file(layout.Binary+".prev") != "<none>" || r.file(layout.PendingUpdate) != "<none>" {
			t.Errorf("%s: the build changed", name)
		}
		if _, err := os.Stat(filepath.Join(r.dir, "update")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: downloads left", name)
		}
		if len(r.exits) != 0 {
			t.Errorf("%s: restarted", name)
		}
	}
}

func TestCheckFailures(t *testing.T) {
	key, other := newKey(t), newKey(t)
	g := newGitHub(t)
	g.publish(makeRelease(t, other, "1.0.1", nil), false) // signed by a key this build does not trust
	r := newRouter(t, g, key, "1.0.0")
	if s := r.check(); s.State != StateFailed || !strings.Contains(s.Reason, "not signed by a trusted key") || s.Available != nil {
		t.Errorf("unknown key: %+v", s)
	}
	g.releases = nil
	g.publish(makeRelease(t, key, "1.0.2", func(m *Manifest) { m.Models = []string{"MU5252"} }), false)
	if s := r.check(); s.State != StateFailed || !strings.Contains(s.Reason, "does not run on this router") {
		t.Errorf("another model: %+v", s)
	}
	g.releases = nil // no release at all: the latest link answers 404, which is nothing to install, not a failure
	if s := r.check(); s.State != StateIdle || s.Reason != "" {
		t.Errorf("nothing released: %+v", s)
	}
	// A latest release without its signature is skipped, as the API path skips an incomplete release.
	g.publish(makeRelease(t, key, "1.0.3", nil), false)
	delete(g.files, "v1.0.3/"+SignatureAsset)
	if s := r.check(); s.State != StateIdle || s.Available != nil {
		t.Errorf("no signature: %+v", s)
	}
}

func TestRefusesARedirectToPlainHTTP(t *testing.T) {
	key := newKey(t)
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "x") }))
	defer plain.Close()

	// Stable: the latest link redirects to plain http.
	g := newGitHub(t)
	g.publish(makeRelease(t, key, "1.0.1", nil), false)
	g.plain = plain.URL
	r := newRouter(t, g, key, "1.0.0")
	if s := r.check(); s.State != StateFailed || !strings.Contains(s.Reason, "refusing a redirect to http") {
		t.Errorf("stable, a plain http redirect: %+v", s)
	}

	// Beta: the API names plain http asset links.
	g2 := newGitHub(t)
	g2.publish(makeRelease(t, key, "1.1.0-beta.1", nil), true)
	for i := range g2.releases[0].Assets {
		g2.releases[0].Assets[i].URL = plain.URL + "/" + g2.releases[0].Assets[i].Name
	}
	r2 := newRouter(t, g2, key, "1.0.0")
	beta := Beta
	if _, err := r2.u.SetSettings(&beta, nil); err != nil {
		t.Fatal(err)
	}
	if s := r2.check(); s.State != StateFailed {
		t.Errorf("beta, a plain http asset: %+v", s)
	}
}

// Stable never asks the API: many routers behind one carrier address share
// its 60 requests an hour. The download links are outside that quota.
func TestStableUsesTheDownloadLinksNotTheAPI(t *testing.T) {
	key := newKey(t)
	g := newGitHub(t)
	g.publish(makeRelease(t, key, "1.0.1", nil), false)
	g.publish(makeRelease(t, key, "1.1.0-beta.1", func(m *Manifest) { m.Channel = Beta }), true) // never "latest"
	g.limited = true                                                                             // the API is used up
	r := newRouter(t, g, key, "1.0.0")
	s := r.check()
	if s.State != StateAvailable || s.Available.Version != "1.0.1" || s.Available.Prerelease || g.apiHits() != 0 {
		t.Fatalf("stable: %+v %+v, %d API requests", s, s.Available, g.apiHits())
	}
	// The manifest through the latest link, its signature from the release the manifest names.
	if got, want := g.asked(), []string{webPath + "latest/download/" + ManifestAsset, webPath + "download/v1.0.1/" + ManifestAsset,
		webPath + "download/v1.0.1/" + SignatureAsset}; !slices.Equal(got, want) {
		t.Errorf("asked %q, want %q", got, want)
	}
	if got := g.assetsServed(); !slices.Equal(got, []string{"v1.0.1/" + ManifestAsset, "v1.0.1/" + SignatureAsset}) {
		t.Errorf("served %q", got)
	}
	// Install downloads the files from the release's own links, with every check.
	g.reset()
	if err := r.u.Install("1.0.1"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-r.exits:
	case <-time.After(5 * time.Second):
		t.Fatalf("no restart into 1.0.1: %+v\n%s", r.u.Status(), r.logs)
	}
	for _, name := range []string{ManifestAsset, SignatureAsset, BinaryAsset} {
		if !slices.Contains(g.assetsServed(), "v1.0.1/"+name) {
			t.Errorf("install did not fetch %s from v1.0.1: %q", name, g.assetsServed())
		}
	}
	if g.apiHits() != 0 || r.file(layout.PendingUpdate) != "from=1.0.0 to=1.0.1\n" {
		t.Errorf("install: %d API requests, pending-update %q", g.apiHits(), r.file(layout.PendingUpdate))
	}

	// An up-to-date router reads only the latest manifest: no signature, nothing else.
	r2 := newRouter(t, g, key, "1.0.1")
	g.reset()
	if s := r2.check(); s.State != StateIdle || !slices.Equal(g.assetsServed(), []string{"v1.0.1/" + ManifestAsset}) {
		t.Errorf("up to date: %+v, served %q", s, g.assetsServed())
	}
}

// Beta needs the API to see pre-releases. When its request limit is reached
// the check takes the stable path for that time instead of failing.
func TestBetaFallsBackToStableOnTheRequestLimit(t *testing.T) {
	key := newKey(t)
	g := newGitHub(t)
	g.publish(makeRelease(t, key, "1.0.1", nil), false)
	g.publish(makeRelease(t, key, "1.1.0-beta.1", func(m *Manifest) { m.Channel = Beta }), true)
	r := newRouter(t, g, key, "1.0.0")
	beta := Beta
	if _, err := r.u.SetSettings(&beta, nil); err != nil {
		t.Fatal(err)
	}
	if s := r.check(); s.State != StateAvailable || s.Available.Version != "1.1.0-beta.1" || !s.Available.Prerelease || g.apiHits() != 1 {
		t.Fatalf("beta through the API: %+v, %d API requests", s, g.apiHits())
	}

	g.limited = true
	g.reset()
	s := r.check()
	if s.State != StateAvailable || s.Available.Version != "1.0.1" || s.Reason != "" || g.apiHits() != 1 {
		t.Errorf("rate limit: %+v %+v, %d API requests", s, s.Available, g.apiHits())
	}
	if !strings.Contains(r.logs.String(), "request limit") || !strings.Contains(r.logs.String(), "latest stable release instead") {
		t.Errorf("the fallback must be logged:\n%s", r.logs)
	}
	// On a beta newer than the latest stable the fallback finds nothing: never a downgrade.
	r2 := newRouter(t, g, key, "1.1.0-beta.1")
	if _, err := r2.u.SetSettings(&beta, nil); err != nil {
		t.Fatal(err)
	}
	if s := r2.check(); s.State != StateIdle || s.Reason != "" {
		t.Errorf("rate limit on the newest beta: %+v", s)
	}
	// Review 2, finding 5: on the latest stable, a beta found before stays on offer when the fallback offers
	// nothing.
	r3 := newRouter(t, g, key, "1.0.1")
	if _, err := r3.u.SetSettings(&beta, nil); err != nil {
		t.Fatal(err)
	}
	g.limited = false
	if s := r3.check(); s.State != StateAvailable || s.Available.Version != "1.1.0-beta.1" {
		t.Fatalf("beta through the API: %+v", s)
	}
	g.limited = true
	if s := r3.check(); s.State != StateAvailable || s.Available.Version != "1.1.0-beta.1" || s.Reason != "" {
		t.Errorf("the fallback wiped the beta on offer: %+v", s)
	}
	// Any other API failure is a failure: only the request limit falls back.
	g.limited, g.broken = false, true
	g.reset()
	if s := r.check(); s.State != StateFailed || !strings.Contains(s.Reason, "500") || slices.Contains(g.asked(), webPath+"latest/download/"+ManifestAsset) {
		t.Errorf("an API error: %+v, asked %q", s, g.asked())
	}
}

func TestLauncherNotesBecomeTheStatus(t *testing.T) {
	key := newKey(t)
	g := newGitHub(t)
	g.publish(makeRelease(t, key, "1.0.1", nil), false)
	r := newRouter(t, g, key, "1.0.0")
	// The launcher rolled 1.0.1 back to this build.
	put(t, filepath.Join(r.dir, layout.RolledBack), "from=1.0.0 to=1.0.1 at=1798106400 code=1\n")
	r.u.Started()
	s := r.u.Status()
	want := Event{Kind: EventRolledBack, Version: "1.0.1", From: "1.0.0", At: "2026-12-24T10:00:00Z", Reason: "it failed to start 5 times (last exit code 1)"}
	if s.State != StateRolledBack || s.RolledBackFrom != "1.0.1" || s.Last == nil || *s.Last != want {
		t.Errorf("rolled back: %+v %+v", s, s.Last)
	}
	// 1.0.1 is not offered again; the check ends the rolled-back state.
	if s := r.check(); s.State != StateIdle || s.Available != nil || s.Last.Kind != EventRolledBack {
		t.Errorf("after a rollback 1.0.1 is skipped: %+v", s)
	}
	g.publish(makeRelease(t, key, "1.0.2", nil), false)
	if s := r.check(); s.State != StateAvailable || s.Available.Version != "1.0.2" {
		t.Errorf("a newer one is offered: %+v", s)
	}
	put(t, filepath.Join(r.dir, layout.Stopped), "at=1798106460 code=2\n")
	r.u.Started()
	if l := r.u.Status().Last; l == nil || l.Kind != EventStopped || !strings.Contains(l.Reason, "exit code 2") || l.At != "2026-12-24T10:01:00Z" {
		t.Errorf("stopped: %+v", l)
	}
	for _, name := range []string{layout.RolledBack, layout.Stopped} {
		if r.file(name) != "<none>" {
			t.Errorf("%s must be taken in", name)
		}
	}
	// An update that never got to the swap of the binary: the old build runs, the next start says so.
	put(t, filepath.Join(r.dir, layout.PendingUpdate), "from=1.0.0 to=1.0.2\n")
	put(t, filepath.Join(r.dir, layout.PendingFails), "2\n")
	again := r.updater(g, key, "1.0.0", r.u.Client)
	if s := again.Status(); s.State != StateInstalling {
		t.Errorf("before the healthy start: %+v", s)
	}
	again.Started()
	if l := again.Status().Last; l == nil || l.Kind != EventFailed || l.Version != "1.0.2" || again.Status().State == StateInstalling {
		t.Errorf("interrupted: %+v %+v", l, again.Status())
	}
	if r.file(layout.PendingUpdate) != "<none>" || r.file(layout.PendingFails) != "<none>" {
		t.Error("an interrupted update must be cleared for the launcher too")
	}
	// Rolled back at boot: its fifth start hung until a restart, so there is no exit code.
	put(t, filepath.Join(r.dir, layout.RolledBack), "from=1.0.0 to=1.0.2 at=1798106400 tries=5\n")
	again.Started()
	if l := again.Status().Last; l == nil || l.Kind != EventRolledBack || l.Reason != "it failed to start 5 times" {
		t.Errorf("rolled back at boot: %+v", l)
	}
}

func TestAutoInstall(t *testing.T) {
	key := newKey(t)
	g := newGitHub(t)
	g.publish(makeRelease(t, key, "1.0.1", nil), false)
	r := newRouter(t, g, key, "1.0.0")
	on := true
	if _, err := r.u.SetSettings(nil, &on); err != nil {
		t.Fatal(err)
	}
	if err := r.u.Check(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-r.exits:
	case <-time.After(5 * time.Second):
		t.Fatalf("auto-install did not install: %+v\n%s", r.u.Status(), r.logs)
	}
	if r.file(layout.PendingUpdate) != "from=1.0.0 to=1.0.1\n" {
		t.Error("auto-install must go through the same install")
	}

	// A version whose install failed is not downloaded again by itself every day.
	g2 := newGitHub(t)
	g2.publish(makeRelease(t, key, "1.0.1", nil), false)
	r2 := newRouter(t, g2, key, "1.0.0")
	_, _ = r2.u.SetSettings(nil, &on)
	r2.u.Selftest = func(string) (string, error) { return "", errors.New("exec format error") }
	if err := r2.u.Check(); err != nil {
		t.Fatal(err)
	}
	r2.waitState(StateFailed) // the auto-install ran and failed
	if s := r2.check(); s.State != StateAvailable || len(r2.exits) != 0 {
		t.Errorf("after a failed install: %+v", s)
	}
	served := 0
	for _, p := range g2.assetsServed() {
		if strings.HasSuffix(p, BinaryAsset) {
			served++
		}
	}
	if served != 1 {
		t.Errorf("the binary was downloaded %d times, want 1", served)
	}
}

func TestSettingsAreKept(t *testing.T) {
	key := newKey(t)
	g := newGitHub(t)
	r := newRouter(t, g, key, "1.0.0")
	if s := r.u.Settings(); s != (Settings{Channel: Stable}) {
		t.Errorf("defaults: %+v", s)
	}
	beta, on, bad := Beta, true, "nightly"
	if _, err := r.u.SetSettings(&bad, nil); !errors.Is(err, ErrChannel) {
		t.Errorf("bad channel: %v", err)
	}
	if _, err := r.u.SetSettings(&beta, &on); err != nil {
		t.Fatal(err)
	}
	if r.file("channel") != "beta\n" || r.file("auto-install") != "on\n" {
		t.Errorf("files: %q %q", r.file("channel"), r.file("auto-install"))
	}
	if s := r.updater(g, key, "1.0.0", r.u.Client).Settings(); s != (Settings{Channel: Beta, AutoInstall: true}) {
		t.Errorf("after a restart: %+v", s)
	}
	if fmt.Sprint(r.u.Status().State) != StateIdle {
		t.Error("fresh state must be idle")
	}
}
