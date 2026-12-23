// Package auth checks the owner's password with the router's own admin login
// and keeps Backpocket's browser sessions.
//
// Backpocket never stores the admin password. StockVerifier runs the same login
// the stock web page does (zwrt_web over the local ubus socket) and destroys
// the ZTE session right away; the stock lockout (5 failures, then a wait)
// therefore protects Backpocket's page as well.
package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/devXpro/backpocket/internal/firewall"
)

// ErrLocked means the stock login is locked after too many failures.
type ErrLocked struct{ Seconds int }

func (e ErrLocked) Error() string { return fmt.Sprintf("login locked for %d s", e.Seconds) }

// ErrWrongPassword is returned for a rejected password.
var ErrWrongPassword = errors.New("wrong password")

// StockVerifier checks a password against the router's admin account.
type StockVerifier struct{ Runner firewall.Runner }

type loginInfo struct {
	FailNum  any    `json:"login_fail_num"`
	LockLeft any    `json:"login_fail_lock_lefttime"`
	Salt     string `json:"zte_web_sault"`
}

// Verify returns nil when the password is the admin password.
func (v StockVerifier) Verify(password string) error {
	out, err := v.Runner.Run("ubus", "call", "zwrt_web", "web_login_info", "{}")
	if err != nil {
		return fmt.Errorf("web_login_info: %w: %s", err, out)
	}
	var info loginInfo
	if err := json.Unmarshal([]byte(out), &info); err != nil || info.Salt == "" {
		return fmt.Errorf("web_login_info: unexpected reply %q", out)
	}
	if left := asInt(info.LockLeft); left > 0 {
		return ErrLocked{Seconds: left}
	}
	req, _ := json.Marshal(map[string]string{"password": StockHash(password, info.Salt)})
	out, err = v.Runner.Run("ubus", "call", "zwrt_web", "web_login", string(req))
	if err != nil {
		return fmt.Errorf("web_login: %w: %s", err, out)
	}
	var reply struct {
		Result  any    `json:"result"`
		Session string `json:"ubus_rpc_session"`
	}
	if err := json.Unmarshal([]byte(out), &reply); err != nil {
		return fmt.Errorf("web_login: unexpected reply %q", out)
	}
	if fmt.Sprint(reply.Result) != "0" || reply.Session == "" {
		return ErrWrongPassword
	}
	destroy, _ := json.Marshal(map[string]string{"ubus_rpc_session": reply.Session})
	_, _ = v.Runner.Run("ubus", "call", "session", "destroy", string(destroy))
	return nil
}

// StockHash is the stock web login hash: SHA256(SHA256(password) + salt),
// both rendered as uppercase hex (js/util.js, hexcase=1).
func StockHash(password, salt string) string {
	return upperSHA(upperSHA(password) + salt)
}

func upperSHA(s string) string {
	sum := sha256.Sum256([]byte(s))
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

func asInt(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case string:
		var i int
		_, _ = fmt.Sscan(n, &i)
		return i
	}
	return 0
}

// Sessions keeps browser sessions. Only SHA-256 hashes of the tokens are
// stored, in a 0600 file, so a restart of the daemon does not log anyone out.
type Sessions struct {
	Path string
	TTL  time.Duration
	Now  func() time.Time

	mu      sync.Mutex
	expires map[string]time.Time // token hash -> expiry
}

// Load reads the saved sessions; a missing file is fine.
func (s *Sessions) Load() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expires = map[string]time.Time{}
	b, err := os.ReadFile(s.Path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return json.Unmarshal(b, &s.expires)
}

// New creates a session and returns its token.
func (s *Sessions) New() (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	token := hex.EncodeToString(raw)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prune()
	s.expires[tokenHash(token)] = s.Now().Add(s.TTL)
	return token, s.save()
}

// Valid reports whether token belongs to a live session.
func (s *Sessions) Valid(token string) bool {
	if token == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	exp, ok := s.expires[tokenHash(token)]
	return ok && s.Now().Before(exp)
}

// Drop ends a session.
func (s *Sessions) Drop(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.expires, tokenHash(token))
	_ = s.save()
}

func (s *Sessions) prune() {
	now := s.Now()
	for h, exp := range s.expires {
		if !now.Before(exp) {
			delete(s.expires, h)
		}
	}
}

func (s *Sessions) save() error {
	if s.Path == "" {
		return nil
	}
	b, _ := json.Marshal(s.expires)
	tmp := s.Path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.Path)
}

func tokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}
