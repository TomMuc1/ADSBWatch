// Package update knows new versions of ADSBWatch: the signed file update.json that comes with each release, which
// version is newer, and where the packages are.
package update

import (
	"crypto/ed25519"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Set when a test version is built (Makefile): where it looks for updates, and a key it accepts besides the real ones.
var (
	releases = "https://github.com/TomMuc1/ADSBWatch/releases"
	testKey  = ""
)

const (
	FileName = "update.json"
	// MaxFile is more than update.json ever needs.
	MaxFile = 64 << 10
	// Signed together with the text, so that a signature of these keys for anything else is not valid here.
	purpose = "ADSBWatch update.json 1\n"
)

// LatestURL is where the update.json of the newest release is; versions for testing are never the latest one.
func LatestURL() string { return releases + "/latest/download/" + FileName }

// PackageURL is the address of the package of a version.
func PackageURL(version string) string {
	return releases + "/download/v" + version + "/" + PackageName(version)
}

// PageURL is the page with all changes of a version.
func PageURL(version string) string { return releases + "/tag/v" + version }

// PackageName is the name of the package for the Raspberry Pi.
func PackageName(version string) string { return "adsbwatch_pi_" + version + ".tar.gz" }

// Info describes a version. Fields can be added later; older versions of the program ignore them.
type Info struct {
	Version  string `json:"version"`
	Date     string `json:"date"` // 2006-01-02
	Size     int64  `json:"size"` // of the package
	SHA256   string `json:"sha256"`
	Unpacked int64  `json:"unpacked"` // of all its files
	// News has two to five short lines for each language, at least in English.
	News map[string][]string `json:"news"`
	// Schemas are the versions of the databases it creates. If the running version has others, they are converted.
	Schemas map[string]int `json:"schemas"`
}

// Converts reports whether the databases of a program with these schemas are converted by the update.
func (i Info) Converts(own map[string]int) bool {
	for name, v := range i.Schemas {
		if own[name] != v {
			return true
		}
	}
	return false
}

// NewsIn returns the news in a language, else in English.
func (i Info) NewsIn(lang string) []string {
	if n := i.News[lang]; len(n) > 0 {
		return n
	}
	return i.News["en"]
}

// Command updates in a terminal, as long as the package is what was signed.
func (i Info) Command() string {
	name := PackageName(i.Version)
	return "cd ~ && curl -fLO " + PackageURL(i.Version) + " && echo \"" + i.SHA256 + "  " + name + "\" | sha256sum -c && tar xzf " + name +
		" && sudo bash adsbwatch_installer/install.sh"
}

func (i Info) check() error {
	if _, ok := parse(i.Version); !ok {
		return fmt.Errorf("invalid version %q", i.Version)
	}
	if _, err := time.Parse(time.DateOnly, i.Date); err != nil {
		return fmt.Errorf("invalid date %q", i.Date)
	}
	if b, err := hex.DecodeString(i.SHA256); err != nil || len(b) != 32 {
		return errors.New("invalid SHA-256")
	}
	if i.Size <= 0 || i.Unpacked <= 0 || len(i.News["en"]) == 0 || len(i.Schemas) == 0 {
		return errors.New("incomplete")
	}
	return nil
}

// file is update.json: the text of Info exactly as it was signed, and its signature.
type file struct {
	Signed    string `json:"signed"`
	Signature []byte `json:"signature"`
}

// Sign returns the content of update.json.
func Sign(i Info, key ed25519.PrivateKey) ([]byte, error) {
	if err := i.check(); err != nil {
		return nil, err
	}
	text, err := json.Marshal(i)
	if err != nil {
		return nil, err
	}
	return json.MarshalIndent(file{string(text), ed25519.Sign(key, []byte(purpose+string(text)))}, "", " ")
}

// ErrSignature: update.json was not signed with one of our keys. Nothing in it is used then.
var ErrSignature = errors.New("the signature is not valid")

// Read returns what is in an update.json with a valid signature.
func Read(b []byte) (Info, error) { return ReadWith(b, Keys()...) }

// ReadWith is Read for other keys.
func ReadWith(b []byte, keys ...ed25519.PublicKey) (i Info, err error) {
	var f file
	if err := json.Unmarshal(b, &f); err != nil {
		return i, fmt.Errorf("%s: %w", FileName, err)
	}
	if !slices.ContainsFunc(keys, func(k ed25519.PublicKey) bool {
		return ed25519.Verify(k, []byte(purpose+f.Signed), f.Signature)
	}) {
		return i, ErrSignature
	}
	if err := json.Unmarshal([]byte(f.Signed), &i); err != nil {
		return Info{}, fmt.Errorf("%s: %w", FileName, err)
	}
	if err := i.check(); err != nil {
		return Info{}, fmt.Errorf("%s: %w", FileName, err)
	}
	return i, nil
}

//go:embed public_keys.txt
var publicKeys string

// RealKeys are the public keys of the releases.
func RealKeys() []ed25519.PublicKey { return parseKeys(publicKeys) }

// Keys are the public keys this program accepts.
func Keys() []ed25519.PublicKey { return append(RealKeys(), parseKeys(testKey)...) }

func parseKeys(text string) (keys []ed25519.PublicKey) {
	for _, l := range strings.Split(text, "\n") {
		// A key of another length would make Verify panic.
		if b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(l)); err == nil && len(b) == ed25519.PublicKeySize {
			keys = append(keys, b)
		}
	}
	return keys
}

var versionFormat = regexp.MustCompile(`^(\d{1,4})\.(\d{1,4})\.(\d{1,4})(?:-test(\d{1,4}))?$`)

// parse splits 2.1.0 or 2.1.0-test3; a test version comes before the version itself.
func parse(version string) (p [4]int, ok bool) {
	m := versionFormat.FindStringSubmatch(version)
	if m == nil {
		return p, false
	}
	for i := range p {
		p[i], _ = strconv.Atoi(m[i+1])
	}
	if m[4] == "" {
		p[3] = math.MaxInt
	}
	return p, true
}

// Valid reports whether this is a version as we name them.
func Valid(version string) bool { _, ok := parse(version); return ok }

// IsTest reports whether this is a version for testing.
func IsTest(version string) bool { return Valid(version) && strings.Contains(version, "-test") }

// Newer reports whether version a is newer than b. A version of another form, as when built by hand, is neither newer
// nor older.
func Newer(a, b string) bool {
	x, ok1 := parse(a)
	y, ok2 := parse(b)
	return ok1 && ok2 && slices.Compare(x[:], y[:]) > 0
}
