package update

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestNewer(t *testing.T) {
	order := []string{"1.14.0", "2.0.0-test23", "2.0.0", "2.0.1", "2.1.0-test1", "2.1.0-test2", "2.1.0-test10", "2.1.0", "2.1.1-test1", "2.10.0", "10.0.0"}
	for i, a := range order {
		for j, b := range order {
			if Newer(a, b) != (i > j) {
				t.Errorf("Newer(%s, %s) = %v", a, b, i <= j)
			}
		}
	}
	for _, bad := range []string{"", "dev", "0.0.0-dev", "2.1", "2.1.0.1", "v2.1.0", "2.1.0-test", "2.1.0-rc1", "2.1.0 ", "2.1.0\n", "2.1.0;x", "../2.1.0", "99999.0.0", "-1.0.0"} {
		if Valid(bad) || Newer(bad, "1.0.0") || Newer("1.0.0", bad) {
			t.Errorf("%q is taken as a version", bad)
		}
	}
	if !IsTest("2.1.0-test1") || IsTest("2.1.0") || IsTest("0.0.0-test") {
		t.Error("IsTest")
	}
}

func example() Info {
	return Info{Version: "2.1.0", Date: "2027-01-12", Size: 100, SHA256: strings.Repeat("ab", 32), Unpacked: 300,
		News:    map[string][]string{"en": {"one <b>", "two"}, "de": {"eins", "zwei"}},
		Schemas: map[string]int{"a.db": 3, "b.db": 4}}
}

func TestSignature(t *testing.T) {
	pub, key, _ := ed25519.GenerateKey(nil)
	spare, _, _ := ed25519.GenerateKey(nil)
	keys := []ed25519.PublicKey{spare, pub}
	b, err := Sign(example(), key)
	if err != nil {
		t.Fatal(err)
	}
	i, err := ReadWith(b, keys...)
	if err != nil || i.Version != "2.1.0" || i.News["en"][0] != "one <b>" {
		t.Fatalf("%+v, %v", i, err)
	}
	if _, err := ReadWith(b); !errors.Is(err, ErrSignature) {
		t.Errorf("without keys: %v", err)
	}
	if _, err := ReadWith(b, spare); !errors.Is(err, ErrSignature) {
		t.Errorf("another key: %v", err)
	}
	if _, err := ReadWith(bytes.Replace(b, []byte("2.1.0"), []byte("2.2.0"), 1), keys...); !errors.Is(err, ErrSignature) {
		t.Errorf("changed: %v", err)
	}
	// The same key, but the signature is for the text alone.
	var f file
	json.Unmarshal(b, &f)
	f.Signature = ed25519.Sign(key, []byte(f.Signed))
	other, _ := json.Marshal(f)
	if _, err := ReadWith(other, keys...); !errors.Is(err, ErrSignature) {
		t.Errorf("signed for something else: %v", err)
	}
	for _, bad := range []string{"", "<html>", "{}", "null", `{"signed":"{}","signature":""}`, `{"signed":"{}","signature":"%%"}`} {
		if _, err := ReadWith([]byte(bad), keys...); err == nil {
			t.Errorf("%q: no error", bad)
		}
	}
	for n := range b { // cut off anywhere
		if _, err := ReadWith(b[:n], keys...); err == nil {
			t.Fatalf("first %d bytes: no error", n)
		}
	}
	for what, change := range map[string]func(*Info){
		"version": func(i *Info) { i.Version = "../../x" }, "date": func(i *Info) { i.Date = "soon" },
		"size": func(i *Info) { i.Size = 0 }, "sha": func(i *Info) { i.SHA256 = "ab" },
		"news": func(i *Info) { i.News = nil }, "schemas": func(i *Info) { i.Schemas = nil },
	} {
		i := example()
		change(&i)
		if _, err := Sign(i, key); err == nil {
			t.Errorf("%s: signed", what)
		}
		text, _ := json.Marshal(i)
		b, _ := json.Marshal(file{string(text), ed25519.Sign(key, []byte(purpose+string(text)))})
		if got, err := ReadWith(b, keys...); err == nil || got.Version != "" {
			t.Errorf("%s: read as %+v", what, got)
		}
	}
}

func TestInfo(t *testing.T) {
	i := example()
	for _, c := range []struct {
		own  map[string]int
		want bool
	}{{map[string]int{"a.db": 3, "b.db": 4}, false}, {map[string]int{"a.db": 3, "b.db": 3}, true}, {map[string]int{"a.db": 3}, true}, {nil, true}} {
		if i.Converts(c.own) != c.want {
			t.Errorf("Converts(%v) = %v", c.own, !c.want)
		}
	}
	if i.NewsIn("de")[0] != "eins" || i.NewsIn("fr")[0] != "one <b>" {
		t.Error("NewsIn")
	}
}

func TestKeysAndAddresses(t *testing.T) {
	pub, _, _ := ed25519.GenerateKey(nil)
	text := "# comment\n\n" + base64.StdEncoding.EncodeToString(pub) + " \nabcd\n"
	if k := parseKeys(text); len(k) != 1 || !k[0].Equal(pub) {
		t.Errorf("keys: %v", k)
	}
	for _, l := range strings.Split(publicKeys, "\n") {
		if l != "" && !strings.HasPrefix(l, "#") && len(parseKeys(l)) != 1 {
			t.Errorf("public_keys.txt: %q is not a key", l)
		}
	}
	if testKey != "" {
		t.Error("a test key without a test version")
	}
	if u := PackageURL("2.1.0"); u != "https://github.com/TomMuc1/ADSBWatch/releases/download/v2.1.0/adsbwatch_pi_2.1.0.tar.gz" {
		t.Error(u)
	}
	if u := LatestURL(); u != "https://github.com/TomMuc1/ADSBWatch/releases/latest/download/update.json" {
		t.Error(u)
	}
}
