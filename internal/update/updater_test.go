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

// github is a fake GitHub over TLS: the release list and the asset
// downloads, which go through a redirect as on the real one.
type github struct {
	t        *testing.T
	srv      *httptest.Server
	mu       sync.Mutex
	releases []GitHubRelease
	files    map[string][]byte // "/download/<tag>/<asset>" -> content
	served   []string          // asset paths served
	limited  bool              // answer the API with the rate limit
}

func newGitHub(t *testing.T) *github {
	g := &github{t: t, files: map[string][]byte{}}
	g.srv = httptest.NewTLSServer(http.HandlerFunc(g.serve))
	t.Cleanup(g.srv.Close)
	return g
}

func (g *github) serve(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	switch {
	case r.URL.Path == "/repos/devXpro/backpocket/releases":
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
		_ = json.NewEncoder(w).Encode(g.releases)
	case strings.HasPrefix(r.URL.Path, "/download/"):
		http.Redirect(w, r, "/objects"+strings.TrimPrefix(r.URL.Path, "/download"), http.StatusFound)
	case strings.HasPrefix(r.URL.Path, "/objects/"):
		path := "/download" + strings.TrimPrefix(r.URL.Path, "/objects")
		b, ok := g.files[path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		g.served = append(g.served, path)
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
		path := "/download/" + tag + "/" + name
		g.files[path] = b
		rel.Assets = append(rel.Assets, Asset{Name: name, Size: int64(len(b)), URL: g.srv.URL + path})
	}
	g.releases = append([]GitHubRelease{rel}, g.releases...)
}

func (g *github) assetsServed() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.served)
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
	put(t, filepath.Join(r.dir, layout.Launcher), "#!/bin/sh\n# launcher "+current+"\n")
	client := g.srv.Client()
	client.CheckRedirect = RequireHTTPS
	r.u = r.updater(g, key, current, client)
	return r
}

func (r *router) updater(g *github, key ed25519.PrivateKey, current string, client *http.Client) *Updater {
	u := &Updater{
		Dir: r.dir, API: g.srv.URL + "/repos/devXpro/backpocket", Client: client, Keys: []ed25519.PublicKey{pub(key)},
		Current: current, Model: func() string { return "MU5250" }, Now: func() time.Time { return testNow },
		Log: log.New(r.logs, "", 0),
		Selftest: func(bin string) (string, error) { // the real one asks the binary; the fake reads "binary <version>"
			b, err := os.ReadFile(bin)
			if err != nil || !bytes.HasPrefix(b, []byte("binary ")) {
				return "", errors.New("exec format error")
			}
			return strings.TrimPrefix(string(b), "binary "), nil
		},
		Syntax: func(script string) error { return nil },
		Free:   func(string) (int64, error) { return r.free, nil },
		Exit:   func() { r.exits <- struct{}{} },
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
		s.Available.NotesURL != "https://github.com/devXpro/backpocket/releases/tag/v1.0.1" || s.Available.Size != int64(len("binary 1.0.1")+len("#!/bin/sh\n# launcher 1.0.1\n")) {
		t.Fatalf("stable: %+v %+v", s, s.Available)
	}
	for _, path := range g.assetsServed() {
		if !strings.HasSuffix(path, ManifestAsset) && !strings.HasSuffix(path, SignatureAsset) {
			t.Errorf("a check downloaded %s: only Install may (paid data)", path)
		}
	}
	beta2 := Beta
	if _, err := r.u.SetSettings(&beta2, nil); err != nil {
		t.Fatal(err)
	}
	if s := r.u.Status(); s.State != StateIdle || s.Available != nil {
		t.Errorf("another channel must drop the offer: %+v", s)
	}
	if s := r.check(); s.State != StateAvailable || s.Available.Version != "1.1.0-beta.1" || !s.Available.Prerelease {
		t.Errorf("beta: %+v", s)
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
	for name, want := range map[string]string{
		layout.Binary: string(rel.binary), layout.Binary + ".prev": "binary 1.0.0",
		layout.Launcher: string(rel.launcher), layout.Launcher + ".prev": "#!/bin/sh\n# launcher 1.0.0\n",
		layout.PendingUpdate: "from=1.0.0 to=1.0.1\n",
	} {
		if got := r.file(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	if entries, _ := os.ReadDir(filepath.Join(r.dir, "update")); len(entries) != 0 {
		t.Errorf("downloads left: %v", entries)
	}

	// The launcher starts 1.0.1; once healthy it confirms the update.
	next := r.updater(g, key, "1.0.1", r.u.Client)
	next.Started()
	s := next.Status()
	if s.State != StateIdle || s.Last == nil || *s.Last != (Event{Kind: EventInstalled, Version: "1.0.1", From: "1.0.0", At: "2026-12-24T10:00:00Z"}) {
		t.Errorf("after the restart: %+v %+v", s, s.Last)
	}
	if r.file(layout.PendingUpdate) != "<none>" {
		t.Error("pending-update must go once the new build is healthy")
	}
	if err := next.Install(""); !errors.Is(err, ErrNoUpdate) {
		t.Errorf("install with nothing on offer: %v", err)
	}
}

func TestInstallRefusesABadBuild(t *testing.T) {
	key := newKey(t)
	for name, c := range map[string]struct {
		edit   func(g *github, r *router)
		reason string
	}{
		"tampered binary": {func(g *github, r *router) { g.files["/download/v1.0.1/"+BinaryAsset] = []byte("binary 1.0.X") }, "sha256"},
		"longer binary":   {func(g *github, r *router) { g.files["/download/v1.0.1/"+BinaryAsset] = []byte("binary 1.0.1 and more") }, "larger"},
		"shorter launcher": {func(g *github, r *router) {
			g.files["/download/v1.0.1/"+LauncherAsset] = []byte("#!/bin/sh\n")
		}, "bytes"},
		"does not run": {func(g *github, r *router) {
			r.u.Selftest = func(string) (string, error) { return "", errors.New("exec format error") }
		}, "does not run on this router"},
		"says another version": {func(g *github, r *router) {
			r.u.Selftest = func(string) (string, error) { return "1.0.0", nil }
		}, "says it is"},
		"launcher does not parse": {func(g *github, r *router) {
			r.u.Syntax = func(string) error { return errors.New("syntax error: unexpected fi") }
		}, "does not parse"},
		"no space":      {func(g *github, r *router) { r.free = 100 }, "not enough space"},
		"manifest gone": {func(g *github, r *router) { delete(g.files, "/download/v1.0.1/"+ManifestAsset) }, "404"},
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
	g.limited = true
	if s := r.check(); s.State != StateFailed || !strings.Contains(s.Reason, "request limit") {
		t.Errorf("rate limit: %+v", s)
	}
	g.limited = false
	g.releases = nil
	if s := r.check(); s.State != StateIdle || s.Reason != "" {
		t.Errorf("nothing released: %+v", s)
	}
}

func TestRefusesARedirectToPlainHTTP(t *testing.T) {
	key := newKey(t)
	g := newGitHub(t)
	g.publish(makeRelease(t, key, "1.0.1", nil), false)
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "x") }))
	defer plain.Close()
	g.releases[0].Assets[0].URL = plain.URL // http
	for i, a := range g.releases[0].Assets {
		if a.Name == ManifestAsset {
			g.releases[0].Assets[i].URL = plain.URL + "/manifest.json"
		}
	}
	r := newRouter(t, g, key, "1.0.0")
	if s := r.check(); s.State != StateFailed {
		t.Errorf("a plain http asset: %+v", s)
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
	// An update that never got to the swap of the binary: the old build runs.
	put(t, filepath.Join(r.dir, layout.PendingUpdate), "from=1.0.0 to=1.0.2\n")
	r.u.Started()
	if l := r.u.Status().Last; l == nil || l.Kind != EventFailed || l.Version != "1.0.2" {
		t.Errorf("interrupted: %+v", l)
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
	r2.check()
	r2.settle()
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
