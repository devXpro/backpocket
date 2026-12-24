package daemon

import (
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

// The page's languages, as in Pocket Router.
var pageLangs = []string{"ar", "de", "en", "es", "fr", "it", "nl", "pl", "pt-BR", "ru", "tr", "uk", "zh-Hans", "zh-Hant"}

// headlineKeys are the strings shown as titles: section and panel names, group headers, dialog titles.
func headlineKey(k string) bool {
	return strings.HasPrefix(k, "nav.") || strings.HasSuffix(k, ".title") || slices.Contains([]string{
		"vpn.profiles", "vpn.add", "add.title", "dev.traffic", "dev.speed", "dev.details", "dev.connected", "dev.offline",
		"sys.version", "sys.settings", "sys.about", "sys.page", "sys.danger", "sys.remove", "sys.offer", "sys.offer.beta",
		"signin.button", "removed.title",
	}, k)
}

// langFile is one language: a key's value is a string, or plural forms by Intl.PluralRules category.
func langFile(t *testing.T, name string) map[string]any {
	t.Helper()
	b, err := i18nFS.ReadFile("web/i18n/" + name + ".json")
	if err != nil {
		t.Fatal(err)
	}
	if !utf8.Valid(b) {
		t.Fatalf("%s.json is not UTF-8", name)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("%s.json: %v", name, err)
	}
	return m
}

var placeholder = regexp.MustCompile(`\{(\w+)\}`)

// forms returns a value's texts (one, or one per plural form) and the error in its shape.
func forms(v any) ([]string, string) {
	switch v := v.(type) {
	case string:
		return []string{v}, ""
	case map[string]any:
		if _, ok := v["other"]; !ok {
			return nil, `plural forms without "other"`
		}
		var out []string
		for cat, f := range v {
			s, ok := f.(string)
			if !ok || !slices.Contains([]string{"zero", "one", "two", "few", "many", "other"}, cat) {
				return nil, "bad plural form " + cat
			}
			out = append(out, s)
		}
		return out, ""
	}
	return nil, "neither a string nor plural forms"
}

func placeholders(texts []string) []string {
	var out []string
	for _, s := range texts {
		for _, m := range placeholder.FindAllStringSubmatch(s, -1) {
			if !slices.Contains(out, m[1]) {
				out = append(out, m[1])
			}
		}
	}
	slices.Sort(out)
	return out
}

func TestI18nFilesMatchEnglish(t *testing.T) {
	var names []string
	_ = fs.WalkDir(i18nFS, "web/i18n", func(p string, d fs.DirEntry, _ error) error {
		if !d.IsDir() {
			names = append(names, strings.TrimSuffix(strings.TrimPrefix(p, "web/i18n/"), ".json"))
		}
		return nil
	})
	if !slices.Equal(names, pageLangs) {
		t.Fatalf("the embedded languages are %v, want %v", names, pageLangs)
	}
	en := langFile(t, "en")
	for _, name := range pageLangs {
		m := langFile(t, name)
		for k := range en {
			if _, ok := m[k]; !ok {
				t.Errorf("%s.json lacks %q", name, k)
			}
		}
		for k, v := range m {
			ev, ok := en[k]
			if !ok {
				t.Errorf("%s.json has %q, which en.json has not", name, k)
				continue
			}
			texts, bad := forms(v)
			if bad != "" {
				t.Errorf("%s.json %q: %s", name, k, bad)
				continue
			}
			want, _ := forms(ev)
			// Plural forms may leave the count out ("One more try"), but never bring a placeholder en lacks.
			got, all := placeholders(texts), placeholders(want)
			if _, plural := v.(map[string]any); plural {
				for _, p := range got {
					if !slices.Contains(all, p) {
						t.Errorf("%s.json %q: {%s} is not in en.json", name, k, p)
					}
				}
			} else if !slices.Equal(got, all) {
				t.Errorf("%s.json %q: placeholders %v, en.json has %v", name, k, got, all)
			}
		}
	}
}

func TestI18nHeadlinesNeverSayRoot(t *testing.T) {
	root := regexp.MustCompile(`(?i)(^|[^\p{L}])(root|рут)([^\p{L}]|$)`)
	for _, name := range pageLangs {
		for k, v := range langFile(t, name) {
			texts, _ := forms(v)
			for _, s := range texts {
				if headlineKey(k) && root.MatchString(s) {
					t.Errorf("%s.json %q says root: %q", name, k, s)
				}
			}
		}
	}
}

func TestPageAndI18nAreServed(t *testing.T) {
	d, _ := newDaemon(t)
	h := d.Handler("192.168.0.1:9191")
	get := func(host, path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://"+host+path, nil))
		return rec
	}
	if rec := get("192.168.0.1:9191", "/"); rec.Code != http.StatusOK || rec.Body.String() != string(indexHTML) {
		t.Errorf("page: %d", rec.Code)
	}
	if !strings.Contains(string(indexHTML), `fetch("/i18n/" + code + ".json")`) {
		t.Error("the page does not load its strings from /i18n/")
	}
	for _, name := range pageLangs {
		want, _ := i18nFS.ReadFile("web/i18n/" + name + ".json")
		rec := get("192.168.0.1:9191", "/i18n/"+name+".json")
		if rec.Code != http.StatusOK || rec.Body.String() != string(want) || !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
			t.Errorf("/i18n/%s.json: %d %s", name, rec.Code, rec.Header().Get("Content-Type"))
		}
	}
	if rec := get("evil.example:9191", "/i18n/en.json"); rec.Code != http.StatusMisdirectedRequest {
		t.Errorf("a foreign Host got the strings: %d", rec.Code)
	}
	for _, p := range []string{"/i18n/xx.json", "/i18n/README.md", "/i18n/", "/i18n/../index.html"} {
		if rec := get("192.168.0.1:9191", p); rec.Code == http.StatusOK {
			t.Errorf("%s answers 200", p)
		}
	}
}
