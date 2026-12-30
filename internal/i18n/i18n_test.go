package i18n

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

func TestTextsComplete(t *testing.T) {
	tab, err := parse(textsTSV)
	if err != nil {
		t.Fatal(err)
	}
	ph := regexp.MustCompile(`\{[a-zA-Z0-9_]+\}`)
	placeholders := func(s string) string {
		p := ph.FindAllString(s, -1)
		sort.Strings(p)
		return strings.Join(p, " ")
	}
	selectable := map[string]bool{}
	for _, l := range Langs {
		selectable[l] = true
	}
	for key, m := range tab {
		for _, l := range Columns {
			if strings.TrimSpace(m[l]) == "" {
				if selectable[l] {
					t.Errorf("%s: column %s is empty", key, l)
				}
			} else if got, want := placeholders(m[l]), placeholders(m[Default]); got != want {
				t.Errorf("%s: placeholders of %s are %q, en has %q", key, l, got, want)
			}
		}
		if strings.HasSuffix(key, ".one") {
			if _, ok := tab[strings.TrimSuffix(key, ".one")+".other"]; !ok {
				t.Errorf("%s: .other is missing", key)
			}
		}
	}
}

// usedKeys finds the literal keys used by the web pages and the Go code.
func usedKeys(t *testing.T) map[string]string {
	used := map[string]string{} // key -> file
	scan := func(path string, re *regexp.Regexp, plural bool) {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range re.FindAllStringSubmatch(string(b), -1) {
			if plural {
				used[m[1]+".one"], used[m[1]+".other"] = path, path
			} else {
				used[m[1]] = path
			}
		}
	}
	webAttr := regexp.MustCompile(`data-i18n(?:-title|-placeholder|-aria)?=["']([^"']+)["']`)
	webT := regexp.MustCompile(`\bt\(\s*["']([a-z0-9_.]+)["']\s*[,)]`)
	webTN := regexp.MustCompile(`\btn\(\s*["']([a-z0-9_.]+)["']\s*,`)
	goT := regexp.MustCompile(`\bi18n\.T\([^,()]+(?:\([^()]*\))?,\s*"([a-z0-9_.]+)"\s*[,)]`)
	goN := regexp.MustCompile(`\bi18n\.N\([^,()]+(?:\([^()]*\))?,\s*"([a-z0-9_.]+)"\s*,`)
	// any Go string literal that looks like a key of the message areas (i18n.E, add(...), httpError ...)
	goE := regexp.MustCompile(`"((?:err|event|mission|alarms)\.[a-z0-9_]+(?:\.[a-z0-9_]+)*)"`)

	web, err := filepath.Glob("../web/static/*")
	if err != nil || len(web) == 0 {
		t.Fatalf("no web files: %v", err)
	}
	for _, p := range web {
		if strings.HasSuffix(p, ".html") || strings.HasSuffix(p, ".js") {
			scan(p, webAttr, false)
			scan(p, webT, false)
			scan(p, webTN, true)
		}
	}
	for _, root := range []string{"../../internal", "../../cmd"} {
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() && strings.HasSuffix(p, ".go") && !strings.HasSuffix(p, "_test.go") {
				scan(p, goT, false)
				scan(p, goN, true)
				scan(p, goE, false)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return used
}

func TestUsedKeysExist(t *testing.T) {
	used := usedKeys(t)
	if used["nav.search"] == "" {
		t.Fatal("scan found no keys, pattern broken?")
	}
	for key, file := range used {
		if _, ok := table[key]; !ok {
			t.Errorf("%s: key %q is not in texts.tsv", file, key)
		}
	}
}

// testHeader follows Columns, so that adding a language does not break the tests below.
// Their rows only fill the first four columns (en, de, fr, es); new ones go last.
var testHeader = "key\t" + strings.Join(Columns, "\t") + "\n"

func TestLookup(t *testing.T) {
	old := table
	defer func() { table = old }()
	var err error
	table, err = parse("# c\n\n" + testHeader + "x.a\tHi {name}\\nbye\t\tSalut {name}\tHola {name}\nc.one\t{n} one\t{n} eins\t{n} un\t{n} uno\nc.other\t{n} many\t{n} viele\t{n} plus\t{n} muchos\n")
	if err != nil {
		t.Fatal(err)
	}
	if got := T("de", "x.a", "name", "T"); got != "Hi T\nbye" {
		t.Errorf("fallback: %q", got)
	}
	if got := T("xx", "no.such"); got != "no.such" {
		t.Errorf("missing: %q", got)
	}
	for _, c := range []struct {
		lang string
		n    int
		want string
	}{{"en", 0, "0 many"}, {"en", 1, "1 one"}, {"de", 2, "2 viele"}, {"fr", 0, "0 un"}, {"fr", 1, "1 un"}, {"fr", 2, "2 plus"},
		{"pt", 0, "0 one"}, {"pt", 2, "2 many"}, {"nl", 0, "0 many"}} {
		if got := N(c.lang, "c", c.n); got != c.want {
			t.Errorf("%s %d: %q, want %q", c.lang, c.n, got, c.want)
		}
	}
	if Table("de")["x.a"] != "Hi {name}\nbye" {
		t.Error("Table fallback")
	}
}

func TestLangsAreColumns(t *testing.T) {
	for i, l := range Langs {
		if Columns[i] != l {
			t.Errorf("Langs[%d] = %s, Columns has %s: selectable languages must be the first columns", i, l, Columns[i])
		}
		if locales[l] == "" {
			t.Errorf("%s has no locale", l)
		}
	}
	if Valid("pt") != (len(Langs) > 6) || Locale("xx") != "en-GB" {
		t.Error("Valid/Locale")
	}
}

func TestParseErrors(t *testing.T) {
	h := testHeader
	tooMany := "a" + strings.Repeat("\tx", len(Columns)+1) + "\n"
	for _, s := range []string{"", "key\ten\tde\n", h + tooMany, h + "a\t1\na\t1\n"} {
		if _, err := parse(s); err == nil {
			t.Errorf("no error for %q", s)
		}
	}
}

func TestErrorPackUnpack(t *testing.T) {
	old := table
	defer func() { table = old }()
	var err error
	table, err = parse(testHeader + "e.outer\tFailed: {error}\tFehlgeschlagen: {error}\tx\ty\ne.inner\tno space ({mb} MB)\tkein Platz ({mb} MB)\tx\ty\n")
	if err != nil {
		t.Fatal(err)
	}
	inner := E("e.inner", "mb", 5)
	outer := E("e.outer", "error", inner)
	if got := outer.Error(); got != "Failed: no space (5 MB)" {
		t.Errorf("Error(): %q", got)
	}
	if got := Msg("de", fmt.Errorf("wrapped: %w", outer)); got != "Fehlgeschlagen: kein Platz (5 MB)" {
		t.Errorf("Msg: %q", got)
	}
	if got := Msg("de", errors.New("plain")); got != "plain" {
		t.Errorf("plain: %q", got)
	}
	p := Pack(outer)
	if got := Unpack("de", p); got != "Fehlgeschlagen: kein Platz (5 MB)" {
		t.Errorf("Unpack(%s): %q", p, got)
	}
	if got := Msg("de", errors.New(p)); got != "Fehlgeschlagen: kein Platz (5 MB)" {
		t.Errorf("Msg of packed text: %q", got)
	}
	if got := Unpack("de", "Datenbank geöffnet: /x"); got != "Datenbank geöffnet: /x" {
		t.Errorf("old text: %q", got)
	}
	if got := Pack(errors.New("x")); got != "x" {
		t.Errorf("Pack plain: %q", got)
	}
}

// TestNoGermanInPages guards against forgotten German texts in the web pages: outside
// comments no umlaut or ß may appear (old stored values are written with \u escapes).
func TestNoGermanInPages(t *testing.T) {
	comments := regexp.MustCompile(`(?s)/\*.*?\*/|<!--.*?-->|(?m)^\s*//.*$|\s//\s.*$`)
	german := regexp.MustCompile(`[äöüÄÖÜß]`)
	files, _ := filepath.Glob("../web/static/*")
	for _, p := range files {
		if !strings.HasSuffix(p, ".html") && !strings.HasSuffix(p, ".js") {
			continue
		}
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		code := comments.ReplaceAllString(string(b), "")
		for i, line := range strings.Split(code, "\n") {
			if german.MatchString(line) {
				t.Errorf("%s: German text outside comments (after removing comments, line %d): %s", p, i+1, strings.TrimSpace(line))
			}
		}
	}
}

// Every language has the abbreviations of large numbers (fmt.million, fmt.billion) and the decimal sign.
func TestNumberAbbreviations(t *testing.T) {
	for _, lang := range Columns {
		for _, key := range []string{"fmt.million", "fmt.billion"} {
			if s := T(lang, key, "n", "X"); !strings.Contains(s, "X") || len(s) < 2 {
				t.Errorf("%s %s: %q", lang, key, s)
			}
			if raw, ok := table[key]; !ok || raw[lang] == "" {
				t.Errorf("%s %s: no own text", lang, key)
			}
		}
		if table["fmt.decimal"][lang] == "" {
			t.Errorf("%s: no decimal sign", lang)
		}
	}
}
