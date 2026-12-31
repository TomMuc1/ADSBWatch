package main

import (
	"archive/tar"
	"compress/gzip"
	"crypto/ed25519"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"adsbwatch/internal/update"
)

const news = "# x\n[en]\n- one\n- two\n[de]\n- eins\n- zwei\n"

// project makes a project folder with a package and goes there.
func project(t *testing.T, version string) (pkg string) {
	t.Helper()
	t.Chdir(t.TempDir())
	write(t, "docs/news/3.0.0.txt", news)
	write(t, publicFile, "# keys\n")
	write(t, "schemas", "a.db 3\nb.db 4\n")
	pkg = "dist/" + update.PackageName(version)
	write(t, pkg, "")
	f, err := os.Create(pkg)
	if err != nil {
		t.Fatal(err)
	}
	z := gzip.NewWriter(f)
	w := tar.NewWriter(z)
	for _, name := range []string{"x/a", "x/b"} {
		w.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: 1000})
		w.Write(make([]byte, 1000))
	}
	w.Close()
	z.Close()
	f.Close()
	return pkg
}

func write(t *testing.T, path, text string) {
	t.Helper()
	os.MkdirAll(filepath.Dir(path), 0o755)
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func fails(t *testing.T, what, want string, err error) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("%s: %v, want an error with %q", what, err, want)
	}
}

func TestMakeAndVerify(t *testing.T) {
	const v, out = "3.0.0-test2", "dist/update/update.json"
	pkg := project(t, v)
	// A copy of the source without keys: no file, and no key is made.
	if err := run([]string{"test"}); err != nil || exists(privateDir) {
		t.Fatalf("test key without %s: %v", privateDir, err)
	}
	if err := run([]string{"make", v, pkg, "schemas", out}); err != nil || exists(out) {
		t.Fatalf("without keys: %v", err)
	}
	os.Mkdir(privateDir, 0o700)
	for range 2 { // the second time it is there
		if err := run([]string{"test"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := run([]string{"make", v, pkg, "schemas", out}); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"verify", out, pkg}); err != nil {
		t.Error(err)
	}
	key, err := readKey(filepath.Join(privateDir, testKey))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(out)
	i, err := update.ReadWith(b, key.Public().(ed25519.PublicKey))
	if err != nil || i.Version != v || i.Unpacked != 2000 || i.Schemas["b.db"] != 4 || i.News["de"][1] != "zwei" {
		t.Errorf("%+v, %v", i, err)
	}
	fails(t, "wrong name", "is called", run([]string{"make", "3.0.0-test3", pkg, "schemas", out}))
	write(t, pkg, "something else")
	fails(t, "another package", "not the package", run([]string{"verify", out, pkg}))
}

func TestSetupAndReady(t *testing.T) {
	project(t, "3.0.0")
	os.Mkdir(privateDir, 0o700)
	usb := t.TempDir()
	fails(t, "no folder", "not a folder", setup("nowhere", nil))
	fails(t, "no keys yet", "only test versions", ready("3.0.0", nil))
	os.Chmod(usb, 0o500)
	fails(t, "write-protected", "permission denied", setup(usb, nil))
	os.Chmod(usb, 0o700)
	if err := setup(usb, nil); err != nil { // nothing was left behind
		t.Fatal(err)
	}
	fails(t, "once only", "exists", setup(usb, nil))
	key, err := readKey(filepath.Join(privateDir, mainKey))
	if err != nil {
		t.Fatal(err)
	}
	var keys []ed25519.PublicKey
	b, _ := os.ReadFile(publicFile)
	text := string(b)
	for _, name := range []string{mainKey, spareKey} {
		path := filepath.Join(usb, "adsbwatch_"+name)
		k, err := readKey(path)
		if err != nil {
			t.Fatal(err)
		}
		if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v", name, st.Mode())
		}
		if !strings.Contains(text, "\n"+public(k)+"\n") {
			t.Errorf("%s is not in %s", name, publicFile)
		}
		keys = append(keys, k.Public().(ed25519.PublicKey))
	}
	if !keys[0].Equal(key.Public()) || keys[0].Equal(keys[1]) {
		t.Error("wrong keys")
	}
	fails(t, "keys already", "has keys already", setup(t.TempDir(), keys))
	if err := ready("3.0.0", keys); err != nil {
		t.Error(err)
	}
	fails(t, "one key only", "only test versions", ready("3.0.0", keys[:1]))
	fails(t, "other keys", "does not belong", ready("3.0.0", []ed25519.PublicKey{keys[1], keys[1]}))
	fails(t, "no news", "no such file", ready("3.0.1", keys))
	fails(t, "no version", "not a version", ready("0.0.0-dev", keys))
	for what, text := range map[string]string{
		"one line": "[en]\n- one\n[de]\n- eins\n", "no German": "[en]\n- one\n- two\n", "not as many": news + "- drei\n",
		"no language": "- one\n", "too long": "[en]\n- " + strings.Repeat("x", 101) + "\n", "no item": "[en]\none\n",
	} {
		write(t, "docs/news/3.0.0.txt", text)
		if ready("3.0.0", keys) == nil || ready("3.0.0-test1", keys) == nil {
			t.Errorf("%s: no error", what)
		}
	}
}

func TestNewsOfAllVersions(t *testing.T) {
	t.Chdir("../..")
	files, _ := filepath.Glob(newsDir + "/*")
	if len(files) == 0 {
		t.Error("no news")
	}
	for _, f := range files {
		if _, err := readNews(strings.TrimSuffix(filepath.Base(f), ".txt")); err != nil {
			t.Error(err)
		}
	}
}
