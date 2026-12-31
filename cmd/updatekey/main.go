// Command updatekey makes the keys for updates and the signed update.json of a version (make pi). Run it in the
// project folder. The secret keys are in privat/, which is never published; in a copy of the source without that
// folder packages are built without update.json.
package main

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"adsbwatch/internal/update"
)

const usage = `Usage, in the project folder:
  updatekey setup <folder>     once: make the main and the spare key. The folder, outside this computer, gets both.
  updatekey test               print the public key for test versions, made if it is missing
  updatekey ready <version>    check that keys and news for this version are there
  updatekey make <version> <package> <schemas> <update.json>
                               write update.json; schemas is a file with the output of "adsbwatchd schema"
  updatekey verify <update.json> <package>`

const (
	privateDir = "privat"
	publicFile = "internal/update/public_keys.txt"
	newsDir    = "docs/news"
	mainKey    = "update_key"
	testKey    = "update_key_test"
	spareKey   = "update_key_spare"
	keyNote    = "Secret key for updates of ADSBWatch. Never publish it."
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "updatekey:", err)
		os.Exit(1)
	}
}

func run(a []string) error {
	switch {
	case len(a) == 2 && a[0] == "setup":
		return setup(a[1], update.RealKeys())
	case len(a) == 1 && a[0] == "test":
		if !exists(privateDir) {
			return nil
		}
		path := filepath.Join(privateDir, testKey)
		if !exists(path) {
			if _, err := newKey(path); err != nil {
				return err
			}
		}
		key, err := readKey(path)
		if err == nil {
			fmt.Println(public(key))
		}
		return err
	case len(a) == 2 && a[0] == "ready":
		return ready(a[1], update.RealKeys())
	case len(a) == 5 && a[0] == "make":
		return makeFile(a[1], a[2], a[3], a[4])
	case len(a) == 3 && a[0] == "verify":
		return verify(a[1], a[2])
	}
	return errors.New(usage)
}

func exists(path string) bool { _, err := os.Stat(path); return err == nil }

func public(key ed25519.PrivateKey) string {
	return base64.StdEncoding.EncodeToString(key.Public().(ed25519.PublicKey))
}

// writeNew writes a file that is not there yet, safely onto the disk.
func writeNew(path string, b []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	return errors.Join(err, f.Sync(), f.Close())
}

func keyFile(key ed25519.PrivateKey) []byte {
	return []byte(keyNote + "\n" + base64.StdEncoding.EncodeToString(key.Seed()) + "\n")
}

func newKey(path string) (ed25519.PrivateKey, error) {
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		return nil, err
	}
	return key, writeNew(path, keyFile(key))
}

func readKey(path string) (ed25519.PrivateKey, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	seed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(strings.TrimPrefix(string(b), keyNote)))
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, fmt.Errorf("%s is not a key", path) // without its content
	}
	return ed25519.NewKeyFromSeed(seed), nil
}

// setup makes the keys. If anything fails, what it has made is removed again, so that it can be repeated: no public
// key has been written then.
func setup(folder string, keys []ed25519.PublicKey) (err error) {
	if len(keys) > 0 {
		return fmt.Errorf("%s has keys already; installed versions accept only those", publicFile)
	}
	if st, err := os.Stat(folder); err != nil || !st.IsDir() {
		return fmt.Errorf("%s is not a folder", folder)
	}
	files := []string{filepath.Join(privateDir, mainKey), filepath.Join(folder, "adsbwatch_"+mainKey), filepath.Join(folder, "adsbwatch_"+spareKey)}
	for _, f := range files {
		if exists(f) {
			return fmt.Errorf("%s exists already", f)
		}
	}
	defer func() {
		if err != nil {
			for _, f := range files {
				os.Remove(f)
			}
		}
	}()
	key, err := newKey(files[0])
	if err != nil {
		return err
	}
	if err := writeNew(files[1], keyFile(key)); err != nil {
		return err
	}
	spare, err := newKey(files[2])
	if err != nil {
		return err
	}
	f, err := os.OpenFile(publicFile, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(f, "%s\n%s\n", public(key), public(spare))
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	fmt.Printf("Done. The main key is in %s/%s, it and the spare key are in %s.\n", privateDir, mainKey, folder)
	return nil
}

// keyFor returns the path of the key for a version, "" in a copy of the source without keys.
func keyFor(version string) string {
	switch {
	case !exists(privateDir):
		return ""
	case update.IsTest(version):
		return filepath.Join(privateDir, testKey)
	}
	return filepath.Join(privateDir, mainKey)
}

func ready(version string, keys []ed25519.PublicKey) error {
	if !update.Valid(version) {
		return fmt.Errorf("%q is not a version like 2.1.0 or 2.1.0-test1", version)
	}
	if _, err := readNews(version); err != nil {
		return err
	}
	if update.IsTest(version) {
		return nil
	}
	if len(keys) < 2 {
		return fmt.Errorf("%s has no main and spare key yet: only test versions (%s-test1) can be built. See \"updatekey setup\"", publicFile, version)
	}
	path := keyFor(version)
	if path == "" {
		return nil
	}
	key, err := readKey(path)
	if err != nil {
		return err
	}
	for _, k := range keys {
		if k.Equal(key.Public()) {
			return nil
		}
	}
	return fmt.Errorf("%s does not belong to the keys in %s", path, publicFile)
}

// readNews reads docs/news/<version>.txt; a test version uses those of the version itself.
func readNews(version string) (map[string][]string, error) {
	base, _, _ := strings.Cut(version, "-")
	path := filepath.Join(newsDir, base+".txt")
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	news, lang := map[string][]string{}, ""
	for sc := bufio.NewScanner(f); sc.Scan(); {
		l := strings.TrimSpace(sc.Text())
		item, isItem := strings.CutPrefix(l, "- ")
		switch {
		case l == "" || strings.HasPrefix(l, "#"):
		case strings.HasPrefix(l, "[") && strings.HasSuffix(l, "]"):
			lang = l[1 : len(l)-1]
		case isItem && lang != "" && utf8.RuneCountInString(item) <= 100:
			news[lang] = append(news[lang], item)
		default:
			return nil, fmt.Errorf("%s: %q is not \"[language]\" or \"- news\" of at most 100 characters", path, l)
		}
	}
	for _, lang := range []string{"en", "de"} {
		if n := len(news[lang]); n < 2 || n > 5 || n != len(news["en"]) {
			return nil, fmt.Errorf("%s: two to five lines for [%s] are needed, as many as for [en]; there are %d", path, lang, n)
		}
	}
	return news, nil
}

func makeFile(version, pkg, schemaFile, out string) error {
	path := keyFor(version)
	if path == "" {
		fmt.Printf("No %s: the package has no signature, ADSBWatch will not install it by itself.\n", update.FileName)
		return nil
	}
	if err := ready(version, update.RealKeys()); err != nil {
		return err
	}
	key, err := readKey(path)
	if err != nil {
		return err
	}
	if name := filepath.Base(pkg); name != update.PackageName(version) {
		return fmt.Errorf("the package is called %s, not %s", name, update.PackageName(version))
	}
	i := update.Info{Version: version, Date: time.Now().Format(time.DateOnly), Schemas: map[string]int{}}
	if i.News, err = readNews(version); err != nil {
		return err
	}
	b, err := os.ReadFile(schemaFile)
	if err != nil {
		return err
	}
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var name string
		var v int
		if _, err := fmt.Sscanf(l, "%s %d", &name, &v); err != nil {
			return fmt.Errorf("%s: %q", schemaFile, l)
		}
		i.Schemas[name] = v
	}
	if i.Size, i.Unpacked, i.SHA256, err = measure(pkg); err != nil {
		return err
	}
	if b, err = update.Sign(i, key); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		return err
	}
	return os.WriteFile(out, append(b, '\n'), 0o644)
}

// measure returns the size of a package, that of its files, and its SHA-256.
func measure(pkg string) (size, unpacked int64, sum string, err error) {
	f, err := os.Open(pkg)
	if err != nil {
		return 0, 0, "", err
	}
	defer f.Close()
	h := sha256.New()
	if size, err = io.Copy(h, f); err != nil {
		return 0, 0, "", err
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return 0, 0, "", err
	}
	z, err := gzip.NewReader(f)
	if err != nil {
		return 0, 0, "", err
	}
	for t := tar.NewReader(z); ; {
		e, err := t.Next()
		if err == io.EOF {
			return size, unpacked, hex.EncodeToString(h.Sum(nil)), nil
		}
		if err != nil {
			return 0, 0, "", err
		}
		unpacked += e.Size
	}
}

func verify(file, pkg string) error {
	b, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	i, err := update.Read(b)
	if key, kerr := readKey(filepath.Join(privateDir, testKey)); errors.Is(err, update.ErrSignature) && kerr == nil {
		i, err = update.ReadWith(b, key.Public().(ed25519.PublicKey))
		if err == nil && !update.IsTest(i.Version) {
			err = errors.New("a version that is not for testing is signed with the test key")
		}
	}
	if err != nil {
		return err
	}
	size, unpacked, sum, err := measure(pkg)
	if errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err != nil || size != i.Size || unpacked != i.Unpacked || sum != i.SHA256 {
		return fmt.Errorf("%s is not the package that was signed", pkg)
	}
	fmt.Printf("OK: %s of %s, %d bytes, databases %v\n", i.Version, i.Date, i.Size, i.Schemas)
	return nil
}
