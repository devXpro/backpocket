package ui

import (
	"encoding/json"
	"io/fs"
	"os"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
)

// Languages are the page's 14 languages, Pocket Router's set.
var Languages = []string{"en", "ru", "uk", "de", "pl", "es", "fr", "it", "pt-BR", "nl", "tr", "ar", "zh-Hans", "zh-Hant"}

// pluralCategories are the CLDR plural forms a key may end in.
var pluralCategories = []string{"zero", "one", "two", "few", "many", "other"}

var placeholderRE = regexp.MustCompile(`\{[a-zA-Z]+\}`)

func loadCatalog(t *testing.T, code string) map[string]string {
	t.Helper()
	b, err := fs.ReadFile(webFS, "web/i18n/"+code+".json")
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]string
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("%s.json is not a flat JSON object of strings: %v", code, err)
	}
	return m
}

// baseKey turns "password.wrong.few" into "password.wrong", true.
func baseKey(k string) (string, bool) {
	i := strings.LastIndexByte(k, '.')
	if i > 0 && slices.Contains(pluralCategories, k[i+1:]) {
		return k[:i], true
	}
	return k, false
}

// keySet is the catalog's keys with plural forms folded into "<base>.#".
func keySet(m map[string]string) map[string]bool {
	out := map[string]bool{}
	for k := range m {
		if b, ok := baseKey(k); ok {
			k = b + ".#"
		}
		out[k] = true
	}
	return out
}

func placeholders(s string) []string {
	p := placeholderRE.FindAllString(s, -1)
	sort.Strings(p)
	return slices.Compact(p)
}

func TestCatalogFilesAreTheLanguages(t *testing.T) {
	entries, err := fs.ReadDir(webFS, "web/i18n")
	if err != nil {
		t.Fatal(err)
	}
	var files []string
	for _, e := range entries {
		if path.Ext(e.Name()) == ".json" {
			files = append(files, strings.TrimSuffix(e.Name(), ".json"))
		}
	}
	want := slices.Clone(Languages)
	sort.Strings(want)
	sort.Strings(files)
	if !slices.Equal(files, want) {
		t.Fatalf("catalogs %v, want %v", files, want)
	}
	js, _ := fs.ReadFile(webFS, "web/app.js")
	block := regexp.MustCompile(`(?s)const LANGS = \{(.*?)\};`).FindSubmatch(js)
	if block == nil {
		t.Fatal("no LANGS in app.js")
	}
	var inJS []string
	for _, m := range regexp.MustCompile(`'?([A-Za-z-]+)'?:\s*'`).FindAllSubmatch(block[1], -1) {
		inJS = append(inJS, string(m[1]))
	}
	sort.Strings(inJS)
	if !slices.Equal(inJS, want) {
		t.Fatalf("app.js LANGS %v, want %v", inJS, want)
	}
}

// Every catalog has exactly en's keys (plural forms may differ by language,
// but each plural key has "other"), the same {placeholders}, and no word the
// owner ruled out.
func TestCatalogsMatchEnglish(t *testing.T) {
	en := loadCatalog(t, "en")
	enKeys := keySet(en)
	bad := regexp.MustCompile(`(?i)\broot\b|jailbreak|\bрут\b|джейлбрейк`)
	for _, code := range Languages {
		m := loadCatalog(t, code)
		got := keySet(m)
		for k := range enKeys {
			if !got[k] {
				t.Errorf("%s.json misses %s", code, k)
			}
		}
		for k := range got {
			if !enKeys[k] {
				t.Errorf("%s.json has %s, which en.json doesn't", code, k)
			}
		}
		for k, v := range m {
			ref := k
			if b, ok := baseKey(k); ok {
				if _, has := m[b+".other"]; !has {
					t.Errorf("%s.json: %s has no %s.other", code, k, b)
				}
				ref = b + ".other"
			}
			if want, ok := en[ref]; ok && !slices.Equal(placeholders(v), placeholders(want)) {
				t.Errorf("%s.json %s: placeholders %v, en has %v", code, k, placeholders(v), placeholders(want))
			}
			if strings.TrimSpace(v) == "" {
				t.Errorf("%s.json %s is empty", code, k)
			}
			if bad.MatchString(v) {
				t.Errorf("%s.json %s says %q", code, k, v)
			}
		}
	}
}

// Every key the page or the engine uses exists in en.json.
func TestUsedKeysExist(t *testing.T) {
	en := loadCatalog(t, "en")
	js, _ := fs.ReadFile(webFS, "web/app.js")
	for _, m := range regexp.MustCompile(`\bT\('([a-z_.]+[a-z_])'`).FindAllStringSubmatch(string(js), -1) {
		if _, ok := en[m[1]]; !ok {
			t.Errorf("app.js uses %s, missing from en.json", m[1])
		}
	}
	for _, m := range regexp.MustCompile(`\bTP\('([a-z_.]+[a-z_])'`).FindAllStringSubmatch(string(js), -1) {
		if _, ok := en[m[1]+".other"]; !ok {
			t.Errorf("app.js uses plural %s, missing %s.other in en.json", m[1], m[1])
		}
	}
	for _, f := range []string{"engine.go", "home.go", "connect.go", "ops.go", "diag.go"} {
		src, err := os.ReadFile("../flow/" + f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range regexp.MustCompile(`"(err\.[a-z_]+)"`).FindAllStringSubmatch(string(src), -1) {
			if _, ok := en[m[1]]; !ok {
				t.Errorf("flow/%s uses %s, missing from en.json", f, m[1])
			}
		}
	}
}
