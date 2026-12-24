package daemon

import (
	"crypto/sha256"
	"encoding/base64"
	"regexp"
	"strings"
	"testing"
)

// pageScript returns the page's one inline script and the markup around it.
func pageScript(t *testing.T) (script, markup string) {
	t.Helper()
	page := string(indexHTML)
	start := strings.Index(page, "<script>")
	end := strings.LastIndex(page, "</script>")
	if start < 0 || end < start || strings.Count(page, "<script") != 1 {
		t.Fatal("the page must have exactly one inline <script>")
	}
	return page[start+len("<script>") : end], page[:start] + page[end:]
}

// The page's own Content-Security-Policy allows only its one script, by hash:
// an edit of the script needs the new hash in the meta tag.
func TestPageCSPHashMatchesTheScript(t *testing.T) {
	script, _ := pageScript(t)
	sum := sha256.Sum256([]byte(script))
	want := "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
	if !strings.Contains(string(indexHTML), "script-src "+want+";") {
		t.Errorf("the CSP meta tag lacks the script's hash: put script-src %s in it", want)
	}
	for _, rule := range []string{"default-src 'none'", "connect-src 'self'", "base-uri 'none'", "form-action 'none'"} {
		if !strings.Contains(string(indexHTML), rule) {
			t.Errorf("the CSP lacks %q", rule)
		}
	}
}

func TestPageUsesEveryEndpointAndNoInlineHandlers(t *testing.T) {
	page := string(indexHTML)
	for _, want := range []string{
		`fetch("/api/v1/status"`, `fetch("/api/v1/profiles"`, `"/api/v1/profiles" + (save ? "" : "?dry_run=1")`,
		`send("PATCH", "/api/v1/profiles/"`, `send("DELETE", "/api/v1/profiles/"`, `post("/api/v1/tunnel"`,
		`fetch("/api/v1/clients"`, `post("/api/v1/clients/limit"`, `post("/api/v1/clients/reset"`,
		`fetch("/api/v1/system"`, `"/api/v1/system/update/check"`, `"/api/v1/system/update/install"`,
		`"/api/v1/system/settings"`, `post("/api/v1/system/uninstall"`, `post("/api/v1/login"`, `post("/api/v1/logout")`,
		`"X-Backpocket": "1"`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("the page lacks %s", want)
		}
	}
	_, markup := pageScript(t)
	if m := regexp.MustCompile(`(?i)\son[a-z]+\s*=`).FindString(markup); m != "" {
		t.Errorf("an inline event handler in the markup: %q", m)
	}
	if len(indexHTML) > 120*1024 {
		t.Errorf("the page is %d bytes, over 120 KB", len(indexHTML))
	}
}

// The owner's rule: no "root" in a headline, in any language of the page.
func TestPageHeadlinesNeverSayRoot(t *testing.T) {
	page := string(indexHTML)
	if m := regexp.MustCompile(`(?i)<(h1|h2|title)[^>]*>[^<]*(root|рут)`).FindString(page); m != "" {
		t.Errorf("a headline says root: %q", m)
	}
	// Titles and labels in the dictionaries: keys ending in .title, .t, nav.*, sys.danger and the like.
	titles := regexp.MustCompile(`"((?:nav|[a-z]+\.title|[a-z.]+\.t|sys\.(?:danger|remove|about|settings)))":\s*"([^"]*)"`)
	for _, m := range titles.FindAllStringSubmatch(page, -1) {
		if regexp.MustCompile(`(?i)\b(root|рут)`).MatchString(m[2]) {
			t.Errorf("the title %s says root: %q", m[1], m[2])
		}
	}
}
