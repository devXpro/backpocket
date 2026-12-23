// Package profiles keeps the owner's WireGuard client profiles on disk:
//
//	<Dir>/<id>.conf  the configuration as given (mode 0600, Dir 0700)
//	<MetaPath>       {"profiles": [{"id", "name", "created_at"}, ...]}
//
// The order of the list in MetaPath is the owner's order (new profiles go to
// the end). Every write is atomic: a temporary file, fsync, rename. A new
// profile's file is written before its metadata entry and removed after it,
// so a crash can leave an unused file behind, never an entry without a file.
//
// A Store is not safe for concurrent use; the daemon serializes access.
package profiles

import (
	"bytes"
	"crypto/rand"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/devXpro/backpocket/internal/atomicfile"
	"github.com/devXpro/backpocket/internal/wgconf"
)

// Limits of the store.
const (
	MaxProfiles   = 20
	MaxConfigSize = 16 << 10 // bytes of configuration text
	MaxNameLen    = 40       // characters, after trimming
)

// Errors returned by the store. Configuration errors wrap ErrInvalidConfig
// together with the wgconf error (ErrTooManyPeers, ErrMissingField or a plain
// syntax error).
var (
	ErrNotFound      = errors.New("profile not found")
	ErrLimitReached  = fmt.Errorf("at most %d profiles", MaxProfiles)
	ErrNameRequired  = errors.New("name is required")
	ErrNameTooLong   = fmt.Errorf("name is longer than %d characters", MaxNameLen)
	ErrNameTaken     = errors.New("another profile has this name")
	ErrTooLarge      = fmt.Errorf("config is larger than %d KiB", MaxConfigSize>>10)
	ErrInvalidConfig = errors.New("invalid config")
)

// Meta is what MetaPath keeps for one profile.
type Meta struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
}

type metaFile struct {
	Profiles []Meta `json:"profiles"`
}

// Store is the profile store. Set the fields, then call Load.
type Store struct {
	Dir      string
	MetaPath string
	Now      func() time.Time

	list        []Meta
	initialized bool
}

// Load reads the metadata. A missing file leaves the store uninitialized
// (Initialized reports false), which is the cue for the one-time import of
// the legacy profile.
func (s *Store) Load() error {
	s.list, s.initialized = nil, false
	b, err := os.ReadFile(s.MetaPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var f metaFile
	if err := json.Unmarshal(b, &f); err != nil {
		return fmt.Errorf("%s: %w", s.MetaPath, err)
	}
	seen := map[string]bool{}
	for _, m := range f.Profiles {
		if !ValidID(m.ID) || seen[m.ID] {
			return fmt.Errorf("%s: bad or repeated profile id %q", s.MetaPath, m.ID)
		}
		seen[m.ID] = true
	}
	s.list, s.initialized = f.Profiles, true
	return nil
}

// Initialized reports whether the metadata file exists. Deleting every
// profile keeps the store initialized.
func (s *Store) Initialized() bool { return s.initialized }

// List returns the profiles in the owner's order.
func (s *Store) List() []Meta { return slices.Clone(s.list) }

// Get returns one profile's metadata.
func (s *Store) Get(id string) (Meta, bool) {
	if i := s.index(id); i >= 0 {
		return s.list[i], true
	}
	return Meta{}, false
}

// Profile reads and parses one profile.
func (s *Store) Profile(id string) (*wgconf.Profile, error) {
	if s.index(id) < 0 {
		return nil, ErrNotFound
	}
	b, err := os.ReadFile(s.confPath(id))
	if err != nil {
		return nil, err
	}
	return ParseConfig(b)
}

// ParseConfig checks the size of a configuration and parses it.
func ParseConfig(config []byte) (*wgconf.Profile, error) {
	if len(config) > MaxConfigSize {
		return nil, ErrTooLarge
	}
	p, err := wgconf.Parse(bytes.NewReader(config))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}
	return p, nil
}

// Check validates a new profile without saving it: the profile limit, the
// name, then the configuration. With allowNoName an empty name passes (a
// preview before the owner picks a name); the returned name is then empty.
func (s *Store) Check(name string, config []byte, allowNoName bool) (string, *wgconf.Profile, error) {
	if err := s.CheckName(name, allowNoName); err != nil {
		return "", nil, err
	}
	p, err := ParseConfig(config)
	if err != nil {
		return "", nil, err
	}
	return CleanName(name), p, nil
}

// CheckName runs the cheap checks of Check (the profile limit and the name),
// so callers can answer before decoding an image.
func (s *Store) CheckName(name string, allowNoName bool) error {
	if len(s.list) >= MaxProfiles {
		return ErrLimitReached
	}
	_, err := s.cleanName(name, "")
	if allowNoName && errors.Is(err, ErrNameRequired) {
		return nil
	}
	return err
}

// Add validates and saves a new profile under a fresh id.
func (s *Store) Add(name string, config []byte) (Meta, error) {
	id, err := s.NewID()
	if err != nil {
		return Meta{}, err
	}
	return s.Insert(id, name, config)
}

// Insert validates and saves a new profile under id (from NewID). The daemon
// uses it for the legacy import, whose id must be known before the save.
func (s *Store) Insert(id, name string, config []byte) (Meta, error) {
	if !ValidID(id) || s.index(id) >= 0 {
		return Meta{}, fmt.Errorf("profile id %q is not new", id)
	}
	name, _, err := s.Check(name, config, false)
	if err != nil {
		return Meta{}, err
	}
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return Meta{}, err
	}
	if err := os.Chmod(s.Dir, 0o700); err != nil {
		return Meta{}, err
	}
	if err := atomicfile.Write(s.confPath(id), config, 0o600); err != nil {
		return Meta{}, err
	}
	m := Meta{ID: id, Name: name, CreatedAt: s.Now().UTC().Truncate(time.Second)}
	list := append(slices.Clone(s.list), m)
	if err := s.save(list); err != nil {
		_ = os.Remove(s.confPath(id))
		return Meta{}, err
	}
	s.list, s.initialized = list, true
	return m, nil
}

// Rename gives a profile a new name; the id stays.
func (s *Store) Rename(id, name string) (Meta, error) {
	i := s.index(id)
	if i < 0 {
		return Meta{}, ErrNotFound
	}
	clean, err := s.cleanName(name, id)
	if err != nil {
		return Meta{}, err
	}
	list := slices.Clone(s.list)
	list[i].Name = clean
	if err := s.save(list); err != nil {
		return Meta{}, err
	}
	s.list = list
	return list[i], nil
}

// Delete removes a profile: first its metadata entry, then its file (best
// effort: a file left behind is never listed and holds nothing that is not
// already on this disk).
func (s *Store) Delete(id string) error {
	i := s.index(id)
	if i < 0 {
		return ErrNotFound
	}
	list := slices.Delete(slices.Clone(s.list), i, i+1)
	if err := s.save(list); err != nil {
		return err
	}
	s.list = list
	if err := os.Remove(s.confPath(id)); err == nil {
		_ = atomicfile.SyncDir(s.Dir)
	}
	return nil
}

// idEncoding renders ids in lowercase base32: short, opaque, safe in paths.
var idEncoding = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

// NewID returns a random 8-character id that no profile uses.
func (s *Store) NewID() (string, error) {
	for range 16 {
		var b [5]byte
		if _, err := rand.Read(b[:]); err != nil {
			return "", err
		}
		if id := idEncoding.EncodeToString(b[:]); s.index(id) < 0 {
			return id, nil
		}
	}
	return "", errors.New("cannot find a free profile id")
}

// ValidID reports whether id has the form of a profile id. Anything else is
// never turned into a path.
func ValidID(id string) bool {
	if id == "" || len(id) > 32 {
		return false
	}
	for _, c := range id {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}

// CleanName normalizes a name: invalid UTF-8 becomes U+FFFD, control
// characters (tabs, line breaks) become spaces, and the result is trimmed.
func CleanName(name string) string {
	name = strings.ToValidUTF8(name, string(utf8.RuneError))
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, name))
}

// cleanName normalizes a name and checks it; self is the profile being renamed.
func (s *Store) cleanName(name, self string) (string, error) {
	name = CleanName(name)
	switch {
	case name == "":
		return "", ErrNameRequired
	case utf8.RuneCountInString(name) > MaxNameLen:
		return "", ErrNameTooLong
	}
	for _, m := range s.list {
		if m.ID != self && strings.EqualFold(m.Name, name) {
			return "", ErrNameTaken
		}
	}
	return name, nil
}

func (s *Store) index(id string) int {
	if !ValidID(id) {
		return -1
	}
	return slices.IndexFunc(s.list, func(m Meta) bool { return m.ID == id })
}

func (s *Store) confPath(id string) string { return filepath.Join(s.Dir, id+".conf") }

func (s *Store) save(list []Meta) error {
	if list == nil {
		list = []Meta{}
	}
	b, err := json.MarshalIndent(metaFile{Profiles: list}, "", "  ")
	if err != nil {
		return err
	}
	return atomicfile.Write(s.MetaPath, append(b, '\n'), 0o600)
}
