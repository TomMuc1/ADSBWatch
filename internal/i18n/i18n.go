// Package i18n holds all translated texts (texts.tsv, one column per language).
// A missing or empty text falls back to English, then to the key itself.
package i18n

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

//go:embed texts.tsv
var textsTSV string

// Default is the language of new installations and the fallback column.
const Default = "en"

// Columns lists the language columns of texts.tsv in their order. A column may
// still be empty while its translation is in progress.
var Columns = []string{"en", "de", "fr", "es", "nl", "it", "pt"}

// Langs lists the languages that can be selected (their column is complete).
var Langs = []string{"en", "de", "fr", "es", "nl", "it", "pt"}

var locales = map[string]string{"en": "en-GB", "de": "de-DE", "fr": "fr-FR", "es": "es-ES",
	"nl": "nl-NL", "it": "it-IT", "pt": "pt-BR"}

// table maps key -> language -> text.
var table = mustParse(textsTSV)

// Valid reports whether lang can be selected.
func Valid(lang string) bool {
	for _, l := range Langs {
		if l == lang {
			return true
		}
	}
	return false
}

// Locale returns the BCP 47 tag used for number and date formats.
func Locale(lang string) string {
	if l, ok := locales[lang]; ok && Valid(lang) {
		return l
	}
	return locales[Default]
}

func mustParse(s string) map[string]map[string]string {
	t, err := parse(s)
	if err != nil {
		panic("i18n: texts.tsv: " + err.Error())
	}
	return t
}

// parse reads the TSV format: comment lines start with #, empty lines are ignored,
// the first other line is the header "key" plus Columns. Cells may use \n.
func parse(s string) (map[string]map[string]string, error) {
	out := map[string]map[string]string{}
	header := false
	want := "key\t" + strings.Join(Columns, "\t")
	for i, line := range strings.Split(s, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if !header {
			if line != want {
				return nil, fmt.Errorf("line %d: header must be %q", i+1, want)
			}
			header = true
			continue
		}
		c := strings.Split(line, "\t")
		if len(c) > len(Columns)+1 {
			return nil, fmt.Errorf("line %d: too many columns", i+1)
		}
		key := c[0]
		if key == "" {
			return nil, fmt.Errorf("line %d: empty key", i+1)
		}
		if _, dup := out[key]; dup {
			return nil, fmt.Errorf("line %d: duplicate key %q", i+1, key)
		}
		m := map[string]string{}
		for j, lang := range Columns {
			if j+1 < len(c) && c[j+1] != "" {
				m[lang] = strings.ReplaceAll(c[j+1], `\n`, "\n")
			}
		}
		out[key] = m
	}
	if !header {
		return nil, fmt.Errorf("header line missing")
	}
	return out, nil
}

func lookup(lang, key string) string {
	m := table[key]
	if v := m[lang]; v != "" {
		return v
	}
	if v := m[Default]; v != "" {
		return v
	}
	return key
}

// T returns the text for key. args are name/value pairs filling {name} placeholders.
func T(lang, key string, args ...interface{}) string {
	s := lookup(lang, key)
	if len(args) < 2 {
		return s
	}
	pairs := make([]string, 0, len(args))
	for i := 0; i+1 < len(args); i += 2 {
		pairs = append(pairs, fmt.Sprintf("{%v}", args[i]), fmt.Sprint(args[i+1]))
	}
	return strings.NewReplacer(pairs...).Replace(s)
}

// N returns the plural form key.one or key.other for n and fills {n}, with n unless args have a formatted one.
func N(lang, key string, n int, args ...interface{}) string {
	form := ".other"
	if n == 1 || (zeroIsOne(lang) && n == 0) {
		form = ".one"
	}
	return T(lang, key+form, append(append([]interface{}{}, args...), "n", n)...)
}

// zeroIsOne reports whether 0 takes the singular form (French, Brazilian Portuguese).
func zeroIsOne(lang string) bool { return lang == "fr" || lang == "pt" }

// Table returns all texts of one language, with the English fallback merged in.
func Table(lang string) map[string]string {
	out := make(map[string]string, len(table))
	for key := range table {
		out[key] = lookup(lang, key)
	}
	return out
}

// Error is an error whose text is translated when shown. Error() gives English
// (logs); Msg translates it for the user interface. Args are name/value pairs
// like for T; a value that is an error is translated as well.
type Error struct {
	Key  string
	Args []interface{}
}

// E returns an *Error for key with name/value args.
func E(key string, args ...interface{}) error { return &Error{Key: key, Args: args} }

func (e *Error) Error() string { return e.text(Default) }

// Unwrap returns the errors among the args, so that errors.Is and errors.As see the cause.
func (e *Error) Unwrap() (causes []error) {
	for _, a := range e.Args {
		if err, ok := a.(error); ok {
			causes = append(causes, err)
		}
	}
	return causes
}

func (e *Error) text(lang string) string {
	args := make([]interface{}, len(e.Args))
	for i, a := range e.Args {
		args[i] = argText(lang, a)
	}
	return T(lang, e.Key, args...)
}

func argText(lang string, a interface{}) interface{} {
	switch v := a.(type) {
	case error:
		return Msg(lang, v)
	case string:
		return Unpack(lang, v)
	}
	return a
}

// Msg returns the error text in lang. Errors that are not (or do not wrap) an
// *Error keep their own text; a packed text (see Pack) is unpacked.
func Msg(lang string, err error) string {
	if err == nil {
		return ""
	}
	var e *Error
	if errors.As(err, &e) {
		return e.text(lang)
	}
	return Unpack(lang, err.Error())
}

// packed is the stored form of a translatable text: {"k":"key","a":{"name":"value"}}.
type packed struct {
	K string            `json:"k"`
	A map[string]string `json:"a,omitempty"`
}

const packPrefix = `{"k":`

// Pack turns a translatable error into a string that can be stored (database,
// status fields) and translated later with Unpack. Other errors give their text.
func Pack(err error) string {
	if err == nil {
		return ""
	}
	var e *Error
	if !errors.As(err, &e) {
		return err.Error()
	}
	return PackKey(e.Key, e.Args...)
}

// PackKey is Pack for a key and name/value args without building an error first.
func PackKey(key string, args ...interface{}) string {
	p := packed{K: key}
	for i := 0; i+1 < len(args); i += 2 {
		if p.A == nil {
			p.A = map[string]string{}
		}
		v := args[i+1]
		var s string
		if err, ok := v.(error); ok {
			s = Pack(err)
		} else {
			s = fmt.Sprint(v)
		}
		p.A[fmt.Sprint(args[i])] = s
	}
	b, _ := json.Marshal(p)
	return string(b)
}

// PackedKey returns the key of a text made by Pack or PackKey, or "" for any other text.
func PackedKey(s string) string {
	if !strings.HasPrefix(s, packPrefix) {
		return ""
	}
	var p packed
	if json.Unmarshal([]byte(s), &p) != nil {
		return ""
	}
	return p.K
}

// PackedArg returns the argument name of a text made by Pack or PackKey ("" if missing).
func PackedArg(s, name string) string {
	if !strings.HasPrefix(s, packPrefix) {
		return ""
	}
	var p packed
	if json.Unmarshal([]byte(s), &p) != nil {
		return ""
	}
	return p.A[name]
}

// Unpack translates a text made by Pack into lang. Any other text (for example
// old German entries) is returned unchanged.
func Unpack(lang, s string) string {
	if !strings.HasPrefix(s, packPrefix) {
		return s
	}
	var p packed
	if json.Unmarshal([]byte(s), &p) != nil || p.K == "" {
		return s
	}
	args := make([]interface{}, 0, 2*len(p.A))
	for k, v := range p.A {
		args = append(args, k, Unpack(lang, v))
	}
	return T(lang, p.K, args...)
}
