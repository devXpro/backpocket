package profiles

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"

	"github.com/devXpro/backpocket/internal/wgconf"
)

var now = time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)

func newStore(t *testing.T) *Store {
	t.Helper()
	dir := t.TempDir()
	s := &Store{Dir: filepath.Join(dir, "profiles"), MetaPath: filepath.Join(dir, "profiles.json"), Now: func() time.Time { return now }}
	if err := s.Load(); err != nil {
		t.Fatal(err)
	}
	return s
}

// conf returns a valid client config with throwaway keys.
func conf(t *testing.T) []byte {
	t.Helper()
	priv, err := wgtypes.GeneratePrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	peer, err := wgtypes.GeneratePrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	return []byte(fmt.Sprintf("[Interface]\nPrivateKey = %s\nAddress = 10.5.5.7/32\nDNS = 10.5.5.1\n\n[Peer]\nPublicKey = %s\nAllowedIPs = 0.0.0.0/0\nEndpoint = home.example.net:51820\n", priv, peer.PublicKey()))
}

func names(s *Store) string {
	var out []string
	for _, m := range s.List() {
		out = append(out, m.Name)
	}
	return strings.Join(out, ",")
}

func TestAddKeepsOrderAndSurvivesReload(t *testing.T) {
	s := newStore(t)
	if s.Initialized() {
		t.Fatal("a store without metadata must be uninitialized")
	}
	var ids []string
	for _, n := range []string{"Home", "  Office  ", "Parents"} {
		m, err := s.Add(n, conf(t))
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, m.ID)
	}
	if got := names(s); got != "Home,Office,Parents" {
		t.Fatalf("names = %s", got)
	}
	s2 := &Store{Dir: s.Dir, MetaPath: s.MetaPath, Now: s.Now}
	if err := s2.Load(); err != nil {
		t.Fatal(err)
	}
	if !s2.Initialized() || names(s2) != "Home,Office,Parents" {
		t.Fatalf("after reload: %s", names(s2))
	}
	for i, m := range s2.List() {
		if m.ID != ids[i] || !m.CreatedAt.Equal(now) || len(m.ID) != 8 || !ValidID(m.ID) {
			t.Errorf("entry %d = %+v", i, m)
		}
		p, err := s2.Profile(m.ID)
		if err != nil || p.Address.String() != "10.5.5.7/32" {
			t.Errorf("profile %s: %v", m.ID, err)
		}
	}
}

func TestFilesArePrivateAndWritesLeaveNoTemp(t *testing.T) {
	s := newStore(t)
	m, err := s.Add("Home", conf(t))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Rename(m.ID, "Home 2"); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]os.FileMode{s.Dir: 0o700, filepath.Join(s.Dir, m.ID+".conf"): 0o600, s.MetaPath: 0o600} {
		st, err := os.Stat(path)
		if err != nil || st.Mode().Perm() != want {
			t.Errorf("%s: mode %v, want %v (%v)", path, st.Mode().Perm(), want, err)
		}
	}
	for _, dir := range []string{s.Dir, filepath.Dir(s.MetaPath)} {
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if strings.Contains(e.Name(), ".tmp") {
				t.Errorf("temporary file left: %s", e.Name())
			}
		}
	}
}

func TestFailedWriteChangesNothing(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	s := newStore(t)
	if _, err := s.Add("Home", conf(t)); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(s.MetaPath)
	if err := os.Chmod(s.Dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(s.Dir, 0o700) })
	// The store keeps the directory at 0700 itself, so make the parent
	// read-only too: neither file can be written.
	parent := filepath.Dir(s.MetaPath)
	if err := os.Chmod(parent, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })
	if _, err := s.Add("Office", conf(t)); err == nil {
		t.Fatal("want an error")
	}
	after, _ := os.ReadFile(s.MetaPath)
	if string(before) != string(after) || names(s) != "Home" {
		t.Errorf("a failed add changed the store: %s", names(s))
	}
}

func TestLimits(t *testing.T) {
	s := newStore(t)
	for i := range MaxProfiles {
		if _, err := s.Add(fmt.Sprintf("P%d", i), conf(t)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Add("One more", conf(t)); !errors.Is(err, ErrLimitReached) {
		t.Errorf("21st profile: %v", err)
	}
	if err := s.CheckName("One more", true); !errors.Is(err, ErrLimitReached) {
		t.Errorf("dry run at the limit: %v", err)
	}

	s = newStore(t)
	c := conf(t)
	exact := append(slices.Clone(c), []byte("#"+strings.Repeat("x", MaxConfigSize-len(c)-2)+"\n")...)
	if len(exact) != MaxConfigSize {
		t.Fatalf("test config is %d bytes", len(exact))
	}
	if _, err := s.Add("Exact", exact); err != nil {
		t.Errorf("16 KiB exactly must pass: %v", err)
	}
	if _, err := s.Add("Over", append(exact, '\n')); !errors.Is(err, ErrTooLarge) {
		t.Errorf("16 KiB + 1: %v", err)
	}
}

func TestNames(t *testing.T) {
	s := newStore(t)
	home, err := s.Add("Home", conf(t))
	if err != nil {
		t.Fatal(err)
	}
	cyrillic := strings.Repeat("Дом", 13) + "!" // 40 characters, 79 bytes
	cases := []struct {
		name string
		want error
	}{
		{"", ErrNameRequired},
		{"   ", ErrNameRequired},
		{"home", ErrNameTaken},
		{" HOME ", ErrNameTaken},
		{strings.Repeat("a", 41), ErrNameTooLong},
		{"  " + strings.Repeat("a", 40) + "  ", nil}, // trimmed first
		{"\t\n", ErrNameRequired},
		{cyrillic, nil},
	}
	for _, c := range cases {
		_, err := s.Add(c.name, conf(t))
		if !errors.Is(err, c.want) {
			t.Errorf("Add(%q) = %v, want %v", c.name, err, c.want)
		}
	}
	for in, want := range map[string]string{"tab\there": "tab here", "line\nbreak\r": "line break", "bad\xffbyte": "bad\uFFFDbyte"} {
		m, err := s.Add(in, conf(t))
		if err != nil || m.Name != want {
			t.Errorf("Add(%q) = %q, %v; want %q", in, m.Name, err, want)
		}
	}
	if m, err := s.Rename(home.ID, "  HOME  "); err != nil || m.Name != "HOME" || m.ID != home.ID {
		t.Errorf("renaming a profile to its own name in other case: %+v %v", m, err)
	}
	if _, err := s.Rename(home.ID, strings.ToLower(cyrillic)); !errors.Is(err, ErrNameTaken) {
		t.Errorf("rename onto another profile's name: %v", err)
	}
	if _, err := s.Rename("zzzzzzzz", "X"); !errors.Is(err, ErrNotFound) {
		t.Errorf("rename unknown: %v", err)
	}
}

func TestDeleteAndInitializedStays(t *testing.T) {
	s := newStore(t)
	m, err := s.Add("Home", conf(t))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(m.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(s.Dir, m.ID+".conf")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("profile file still there: %v", err)
	}
	if err := s.Delete(m.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("second delete: %v", err)
	}
	s2 := &Store{Dir: s.Dir, MetaPath: s.MetaPath, Now: s.Now}
	if err := s2.Load(); err != nil || !s2.Initialized() || len(s2.List()) != 0 {
		t.Errorf("an emptied store must stay initialized: %v %v", err, s2.List())
	}
}

func TestIDsNeverBecomePaths(t *testing.T) {
	s := newStore(t)
	if _, err := s.Add("Home", conf(t)); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"", "../profiles", "..", "a/b", "ABCDEFGH", strings.Repeat("a", 33), "a b"} {
		if ValidID(id) {
			t.Errorf("ValidID(%q)", id)
		}
		if _, ok := s.Get(id); ok {
			t.Errorf("Get(%q) found something", id)
		}
		if _, err := s.Profile(id); !errors.Is(err, ErrNotFound) {
			t.Errorf("Profile(%q) = %v", id, err)
		}
	}
	if err := os.WriteFile(s.MetaPath, []byte(`{"profiles":[{"id":"../../etc","name":"x"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.Load(); err == nil {
		t.Error("metadata with a path as id must be refused")
	}
}

func TestCheckForThePreview(t *testing.T) {
	s := newStore(t)
	name, p, err := s.Check("", conf(t), true)
	if err != nil || name != "" || p == nil {
		t.Fatalf("preview without a name: %q %v", name, err)
	}
	if _, _, err := s.Check("", conf(t), false); !errors.Is(err, ErrNameRequired) {
		t.Errorf("save without a name: %v", err)
	}
	if _, err := os.Stat(s.MetaPath); !errors.Is(err, os.ErrNotExist) {
		t.Error("Check must not write anything")
	}
	two := append(conf(t), []byte("[Peer]\nPublicKey = "+strings.Repeat("A", 43)+"=\nEndpoint = 1.2.3.4:1\n")...)
	_, _, err = s.Check("Two", two, false)
	if !errors.Is(err, ErrInvalidConfig) || !errors.Is(err, wgconf.ErrTooManyPeers) {
		t.Errorf("second peer: %v", err)
	}
	_, _, err = s.Check("Empty", nil, false)
	if !errors.Is(err, ErrInvalidConfig) || !errors.Is(err, wgconf.ErrMissingField) {
		t.Errorf("empty config: %v", err)
	}
}
