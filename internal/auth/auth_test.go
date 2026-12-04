package auth

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The reference value comes from the stock page's algorithm: uppercase hex of
// SHA256(uppercase hex of SHA256("admin") + salt).
func TestStockHash(t *testing.T) {
	got := StockHash("admin", "ABC")
	if len(got) != 64 || strings.ToUpper(got) != got {
		t.Fatalf("hash %q is not 64 uppercase hex chars", got)
	}
	if StockHash("admin", "ABC") == StockHash("admin", "ABD") {
		t.Error("salt is ignored")
	}
	// SHA256("admin") in uppercase hex, to pin the inner step.
	if upperSHA("admin") != "8C6976E5B5410415BDE908BD4DEE15DFB167A9C873FC4BB8A81F6F2AB448A918" {
		t.Error("inner hash differs from SHA-256")
	}
}

type fakeUbus struct {
	password string // the admin password the fake router accepts
	lock     int
	calls    []string
}

func (f *fakeUbus) Run(_ string, args ...string) (string, error) {
	line := strings.Join(args, " ")
	f.calls = append(f.calls, line)
	switch {
	case strings.Contains(line, "web_login_info"):
		return `{"login_fail_num": 5, "login_fail_lock_lefttime": ` + itoa(f.lock) + `, "zte_web_sault": "SALT1"}`, nil
	case strings.Contains(line, "web_login"):
		if strings.Contains(line, StockHash(f.password, "SALT1")) {
			return `{"result": "0", "ubus_rpc_session": "abc123"}`, nil
		}
		return `{"result": "3"}`, nil
	case strings.Contains(line, "session destroy"):
		return "", nil
	}
	return "", errors.New("unexpected call " + line)
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	return "300"
}

func TestVerify(t *testing.T) {
	f := &fakeUbus{password: "s3cret"}
	v := StockVerifier{Runner: f}
	if err := v.Verify("wrong"); !errors.Is(err, ErrWrongPassword) {
		t.Errorf("wrong password: %v", err)
	}
	if err := v.Verify("s3cret"); err != nil {
		t.Errorf("right password: %v", err)
	}
	if last := f.calls[len(f.calls)-1]; !strings.Contains(last, "session destroy") || !strings.Contains(last, "abc123") {
		t.Errorf("the ZTE session must be destroyed, last call %q", last)
	}
	for _, c := range f.calls {
		if strings.Contains(c, "s3cret") {
			t.Fatal("the plain password reached a command line")
		}
	}
	f.lock = 300
	var locked ErrLocked
	if err := v.Verify("s3cret"); !errors.As(err, &locked) || locked.Seconds != 300 {
		t.Errorf("locked: %v", err)
	}
}

func TestSessions(t *testing.T) {
	now := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "sessions.json")
	s := &Sessions{Path: path, TTL: time.Hour, Now: func() time.Time { return now }}
	if err := s.Load(); err != nil {
		t.Fatal(err)
	}
	tok, err := s.New()
	if err != nil || !s.Valid(tok) || s.Valid("nope") || s.Valid("") {
		t.Fatalf("new session: %v", err)
	}
	s2 := &Sessions{Path: path, TTL: time.Hour, Now: func() time.Time { return now }}
	if err := s2.Load(); err != nil || !s2.Valid(tok) {
		t.Fatal("session lost across a restart")
	}
	now = now.Add(2 * time.Hour)
	if s2.Valid(tok) {
		t.Error("expired session still valid")
	}
	now = now.Add(-2 * time.Hour)
	s2.Drop(tok)
	if s2.Valid(tok) {
		t.Error("dropped session still valid")
	}
}
