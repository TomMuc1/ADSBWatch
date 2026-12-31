package update

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"adsbwatch/internal/i18n"
)

type entry struct {
	name, text string
	kind       byte // 0 = file, or folder with a / at the end
}

func pack(t *testing.T, entries ...entry) (b []byte, unpacked int64) {
	t.Helper()
	var buf bytes.Buffer
	z := gzip.NewWriter(&buf)
	w := tar.NewWriter(z)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Typeflag: e.kind, Mode: 0o4755, Size: int64(len(e.text))}
		if e.kind == 0 {
			h.Typeflag = tar.TypeReg
			if strings.HasSuffix(e.name, "/") {
				h.Typeflag = tar.TypeDir
			}
		}
		if h.Typeflag != tar.TypeReg {
			h.Size, h.Linkname = 0, e.text
		}
		if err := w.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Size > 0 {
			io.WriteString(w, e.text)
		}
		unpacked += h.Size
	}
	w.Close()
	z.Close()
	return buf.Bytes(), unpacked
}

func TestUnpack(t *testing.T) {
	good := []entry{{name: "adsbwatch_installer/"}, {name: "adsbwatch_installer/install.sh", text: "echo"},
		{name: "adsbwatch_installer/sub/README.txt", text: "read"}, {name: "adsbwatch_installer/adsbwatchd_other", text: "program"}}
	b, size := pack(t, good...)
	dir := t.TempDir()
	if err := unpack(bytes.NewReader(b), dir, size, otherProgram); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]bool{"install.sh": true, "sub/README.txt": true, "adsbwatchd_other": !strings.HasPrefix(runtime.GOARCH, "arm")} {
		fi, err := os.Stat(filepath.Join(dir, packageFolder, name))
		if (err == nil) != want || err == nil && fi.Mode() != 0o755 {
			t.Errorf("%s: %v %v", name, fi, err)
		}
	}
	for what, bad := range map[string][]entry{
		"up":              {{name: "adsbwatch_installer/../../x", text: "x"}},
		"up at the start": {{name: "../x", text: "x"}},
		"absolute":        {{name: "/tmp/x", text: "x"}},
		"beside":          {{name: "other/x", text: "x"}},
		"similar name":    {{name: "adsbwatch_installer2", text: "x"}},
		"not clean":       {{name: "adsbwatch_installer//x", text: "x"}},
		"link":            {{name: "adsbwatch_installer/x", text: "/etc/passwd", kind: tar.TypeSymlink}},
		"hard link":       {{name: "adsbwatch_installer/x", text: "/etc/passwd", kind: tar.TypeLink}},
		"pipe":            {{name: "adsbwatch_installer/x", kind: tar.TypeFifo}},
		"device":          {{name: "adsbwatch_installer/x", kind: tar.TypeBlock}},
		"folder as link":  {{name: "adsbwatch_installer", text: "/tmp", kind: tar.TypeSymlink}, {name: "adsbwatch_installer/x", text: "x"}},
		"twice":           {{name: "adsbwatch_installer/x", text: "x"}, {name: "adsbwatch_installer/x", text: "y"}},
		"too large":       {{name: "adsbwatch_installer/x", text: strings.Repeat("x", 200)}},
	} {
		b, _ := pack(t, bad...)
		root := t.TempDir()
		dir := filepath.Join(root, "a", "b")
		os.MkdirAll(dir, 0o755)
		if err := unpack(bytes.NewReader(b), dir, 100, otherProgram); !errors.Is(err, errPackage) {
			t.Errorf("%s: %v", what, err)
		}
		if _, err := os.Lstat(filepath.Join(root, "x")); err == nil {
			t.Errorf("%s: written outside", what)
		}
	}
	for n := 0; n < len(b); n += 7 { // cut off
		if err := unpack(bytes.NewReader(b[:n]), t.TempDir(), size, otherProgram); !errors.Is(err, errPackage) {
			t.Fatalf("first %d bytes: %v", n, err)
		}
	}
}

// releasesServer plays the releases page. Each answer can be replaced.
type releasesServer struct {
	info        Info
	file, pack  []byte
	sendPackage http.HandlerFunc
	asked       []string
}

func serve(t *testing.T, version string) (*Updater, *releasesServer, ed25519.PrivateKey) {
	t.Helper()
	pub, key, _ := ed25519.GenerateKey(nil)
	s := &releasesServer{}
	b, size := pack(t, entry{name: "adsbwatch_installer/"}, entry{name: "adsbwatch_installer/install.sh", text: "echo new"},
		entry{name: "adsbwatch_installer/filler", text: strings.Repeat("0123456789", 30000)})
	s.pack = b
	s.info = example()
	s.info.Version, s.info.Size, s.info.Unpacked = version, int64(len(b)), size
	sum := sha256.Sum256(b)
	s.info.SHA256 = hex.EncodeToString(sum[:])
	s.file, _ = Sign(s.info, key)
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.asked = append(s.asked, r.URL.Path)
		if r.UserAgent() != "ADSBWatch" {
			t.Errorf("User-Agent %q", r.UserAgent())
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/"+FileName):
			w.Write(s.file)
		case s.sendPackage != nil:
			s.sendPackage(w, r)
		default:
			w.Write(s.pack)
		}
	}))
	old := releases
	releases = web.URL
	t.Cleanup(func() { web.Close(); releases = old })
	dir := t.TempDir()
	program := filepath.Join(dir, "adsbwatchd")
	os.WriteFile(program, []byte("old"), 0o755)
	u := &Updater{Version: "2.0.0", RunDir: filepath.Join(dir, "run"), WorkDir: filepath.Join(dir, "work"), Program: program, Out: io.Discard,
		Free: func(string) (uint64, error) { return 1 << 40, nil }, keys: []ed25519.PublicKey{pub}}
	u.Install = func(script string, out io.Writer) error {
		if b, err := os.ReadFile(script); err != nil || string(b) != "echo new" {
			t.Errorf("installer: %q, %v", b, err)
		}
		if _, err := os.Stat(u.packageFile()); err == nil {
			t.Error("the package is still there")
		}
		return replace(program, "new")
	}
	return u, s, key
}

func replace(name, text string) error {
	if err := os.WriteFile(name+".new", []byte(text), 0o755); err != nil {
		return err
	}
	return os.Rename(name+".new", name)
}

// ended checks what is left after an update.
func ended(t *testing.T, what string, u *Updater, result, errKey string) Progress {
	t.Helper()
	p, ok := ReadProgress(u.RunDir)
	if !ok || p.Running() || p.Result != result || i18n.PackedKey(p.Error) != errKey {
		t.Errorf("%s: %+v, want %s %s", what, p, result, errKey)
	}
	if _, err := os.Stat(u.WorkDir); err == nil {
		t.Errorf("%s: files are left", what)
	}
	return p
}

func TestUpdate(t *testing.T) {
	u, s, _ := serve(t, "2.1.0")
	os.MkdirAll(filepath.Join(u.WorkDir, "left", "over"), 0o755) // of an update that was killed
	if err := u.Run(context.Background(), "2.1.0"); err != nil {
		t.Fatal(err)
	}
	p := ended(t, "update", u, ResultDone, "")
	if p.Version != "2.1.0" || p.From != "2.0.0" || p.Done != p.Total || p.Total != s.info.Size {
		t.Errorf("%+v", p)
	}
	if got := strings.Join(s.asked, " "); got != "/download/v2.1.0/update.json /download/v2.1.0/adsbwatch_pi_2.1.0.tar.gz" {
		t.Error(got)
	}
	s.asked = nil
	if err := u.Run(context.Background(), ""); err != nil || s.asked[0] != "/latest/download/update.json" {
		t.Error(err, s.asked)
	}
}

func TestUpdateRefused(t *testing.T) {
	_, wrong, _ := ed25519.GenerateKey(nil)
	for _, c := range []struct {
		what, latest, ask, err string
		change                 func(u *Updater, s *releasesServer, key ed25519.PrivateKey)
	}{
		{"the same", "2.0.0", "", "err.update.not_newer", nil},
		{"older", "1.14.0", "1.14.0", "err.update.not_newer", nil},
		{"older, repair", "1.14.0", "", "err.update.not_newer", func(u *Updater, s *releasesServer, key ed25519.PrivateKey) { u.Repair = true }},
		{"built by hand", "2.1.0", "", "err.update.not_newer", func(u *Updater, s *releasesServer, key ed25519.PrivateKey) { u.Version = "dev" }},
		{"another version than asked for", "2.2.0", "2.1.0", "err.update.invalid", nil},
		{"wrong signature", "2.1.0", "", "err.update.invalid", func(u *Updater, s *releasesServer, key ed25519.PrivateKey) { s.file, _ = Sign(s.info, wrong) }},
		{"no space", "2.1.0", "", "err.update.space", func(u *Updater, s *releasesServer, key ed25519.PrivateKey) {
			u.Free = func(string) (uint64, error) { return s.info.Need() - 1, nil }
		}},
		{"changed package", "2.1.0", "", "err.update.package", func(u *Updater, s *releasesServer, key ed25519.PrivateKey) { s.pack[100] ^= 1 }},
		{"longer package", "2.1.0", "", "err.update.package", func(u *Updater, s *releasesServer, key ed25519.PrivateKey) { s.pack = append(s.pack, 0) }},
		{"shorter package", "2.1.0", "", "err.update.package", func(u *Updater, s *releasesServer, key ed25519.PrivateKey) { s.pack = s.pack[:500] }},
		{"no package", "2.1.0", "", "err.update.download", func(u *Updater, s *releasesServer, key ed25519.PrivateKey) { s.sendPackage = http.NotFound }},
		{"connection lost", "2.1.0", "", "err.update.download", func(u *Updater, s *releasesServer, key ed25519.PrivateKey) {
			s.sendPackage = func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Length", fmt.Sprint(len(s.pack)))
				w.Write(s.pack[:500])
			}
		}},
		{"signed, but with a link", "2.1.0", "", "err.update.package", func(u *Updater, s *releasesServer, key ed25519.PrivateKey) {
			s.pack, _ = pack(t, entry{name: "adsbwatch_installer/install.sh", text: "/bin/ls", kind: tar.TypeSymlink})
			sum := sha256.Sum256(s.pack)
			s.info.Size, s.info.SHA256 = int64(len(s.pack)), hex.EncodeToString(sum[:])
			s.file, _ = Sign(s.info, key)
		}},
	} {
		u, s, key := serve(t, c.latest)
		if c.change != nil {
			c.change(u, s, key)
		}
		u.Install = func(string, io.Writer) error { t.Errorf("%s: installed", c.what); return nil }
		if err := u.Run(context.Background(), c.ask); err == nil {
			t.Errorf("%s: no error", c.what)
		}
		ended(t, c.what, u, ResultFailed, c.err)
	}
	u, s, _ := serve(t, "2.0.0")
	u.Repair = true
	if err := u.Run(context.Background(), ""); err != nil {
		t.Errorf("repair: %v", err)
	}
	s.asked = nil
	for _, bad := range []string{"../x", "2.1", "2.1.0/..", "-h"} {
		if err := u.Run(context.Background(), bad); err == nil || len(s.asked) != 0 {
			t.Errorf("%q: %v", bad, err)
		}
	}
}

func TestInstallerResult(t *testing.T) {
	failed := errors.New("exit status 1")
	soon := func() { time.Sleep(500 * time.Millisecond) } // longer than the program is looked at
	for _, c := range []struct {
		what    string
		install func(u *Updater, out io.Writer) error
		result  string
		err     string
	}{
		{"nothing changed", func(u *Updater, out io.Writer) error { return failed }, ResultFailed, "err.update.installer"},
		{"back again", func(u *Updater, out io.Writer) error {
			os.Link(u.Program, u.Program+".old")
			replace(u.Program, "new")
			soon()
			os.Rename(u.Program+".old", u.Program)
			return failed
		}, ResultBack, "err.update.back"},
		{"no answer", func(u *Updater, out io.Writer) error { replace(u.Program, "new"); return failed }, ResultSilent, "err.update.silent"},
	} {
		u, _, _ := serve(t, "2.1.0")
		u.Install = func(_ string, out io.Writer) error {
			fmt.Fprint(out, strings.Repeat("x", 2*keepOutput), "\nthe reason\n")
			return c.install(u, out)
		}
		if err := u.Run(context.Background(), ""); err == nil {
			t.Errorf("%s: no error", c.what)
		}
		p := ended(t, c.what, u, c.result, c.err)
		if !strings.HasSuffix(p.Output, "\nthe reason") || len(p.Output) > keepOutput {
			t.Errorf("%s: output of %d bytes", c.what, len(p.Output))
		}
		if p.Outcome("2.0.0") != c.result || p.Outcome("2.1.0") != ResultDone {
			t.Errorf("%s: outcome", c.what)
		}
	}
}

func TestCancelAndLock(t *testing.T) {
	u, s, _ := serve(t, "2.1.0")
	half := make(chan bool, 1)
	s.sendPackage = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(len(s.pack)))
		w.Write(s.pack[:len(s.pack)/2])
		w.(http.Flusher).Flush()
		half <- true
		<-r.Context().Done()
	}
	u.Install = func(string, io.Writer) error { t.Error("installed"); return nil }
	run := func(ctx context.Context) chan error {
		done := make(chan error, 1)
		go func() { done <- u.Run(ctx, "") }()
		<-half
		return done
	}
	os.MkdirAll(u.RunDir, 0o755)
	os.WriteFile(filepath.Join(u.RunDir, cancelName), nil, 0o644) // too late for the update before
	second := *u
	done := run(context.Background())
	if p, ok := ReadProgress(u.RunDir); !ok || !p.Running() || p.Step != StepLoading || p.Total != s.info.Size {
		t.Errorf("%+v", p)
	}
	if err := second.Run(context.Background(), ""); err == nil || !strings.Contains(err.Error(), "already") {
		t.Errorf("second update: %v", err)
	}
	if p, _ := ReadProgress(u.RunDir); !p.Running() {
		t.Error("the second one has changed the progress")
	}
	os.WriteFile(filepath.Join(u.RunDir, cancelName), nil, 0o644)
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Error(err)
	}
	ended(t, "cancelled", u, ResultCancelled, "")

	ctx, cancel := context.WithCancel(context.Background()) // Ctrl+C
	done = run(ctx)
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Error(err)
	}
	ended(t, "Ctrl+C", u, ResultCancelled, "")

	// Later it is too late.
	s.sendPackage = nil
	u.Install = func(string, io.Writer) error {
		os.WriteFile(filepath.Join(u.RunDir, cancelName), nil, 0o644)
		time.Sleep(500 * time.Millisecond)
		return replace(u.Program, "new")
	}
	if err := u.Run(context.Background(), ""); err != nil {
		t.Error(err)
	}
	ended(t, "cancelled too late", u, ResultDone, "")
}

// Cancelled between the click and the start of this program: that counts.
func TestCancelBeforeStart(t *testing.T) {
	u, _, _ := serve(t, "2.1.0")
	u.Install = func(string, io.Writer) error { t.Error("installed"); return nil }
	os.MkdirAll(u.RunDir, 0o755)
	os.WriteFile(filepath.Join(u.RunDir, cancelName), nil, 0o644)
	if err := u.Run(context.Background(), "2.1.0"); !errors.Is(err, context.Canceled) {
		t.Error(err)
	}
	ended(t, "cancelled", u, ResultCancelled, "")
	if _, err := os.Stat(filepath.Join(u.RunDir, cancelName)); !os.IsNotExist(err) {
		t.Error("the next one would be cancelled, too")
	}
}

// TestCardFull updates on a disk that has less room than it said: once for the package, once only for its files.
func TestCardFull(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("needs hdiutil")
	}
	dir := t.TempDir()
	image, disk := filepath.Join(dir, "small.dmg"), filepath.Join(dir, "disk")
	if out, err := exec.Command("hdiutil", "create", "-size", "2m", "-fs", "HFS+", "-layout", "NONE", image).CombinedOutput(); err != nil {
		t.Skipf("hdiutil: %v %s", err, out)
	}
	if out, err := exec.Command("hdiutil", "attach", "-nobrowse", "-mountpoint", disk, image).CombinedOutput(); err != nil {
		t.Skipf("hdiutil: %v %s", err, out)
	}
	defer exec.Command("hdiutil", "detach", "-force", disk).Run()
	random := make([]byte, 3<<20)
	rand.Read(random)
	for what, content := range map[string]string{"package": string(random), "files": strings.Repeat("x", 20<<20)} {
		u, s, key := serve(t, "2.1.0")
		u.WorkDir = filepath.Join(disk, "work")
		s.pack, s.info.Unpacked = pack(t, entry{name: "adsbwatch_installer/install.sh", text: "echo new"}, entry{name: "adsbwatch_installer/x", text: content})
		sum := sha256.Sum256(s.pack)
		s.info.Size, s.info.SHA256 = int64(len(s.pack)), hex.EncodeToString(sum[:])
		s.file, _ = Sign(s.info, key)
		u.Install = func(string, io.Writer) error { t.Errorf("%s: installed", what); return nil }
		if err := u.Run(context.Background(), ""); !errors.Is(err, syscall.ENOSPC) {
			t.Errorf("%s: %v", what, err)
		}
		if p, _ := ReadProgress(u.RunDir); p.Result != ResultFailed || p.Error == "" {
			t.Errorf("%s: %+v", what, p)
		}
		if _, err := os.Stat(u.WorkDir); err == nil {
			t.Errorf("%s: files are left", what)
		}
	}
}

func TestKilled(t *testing.T) {
	dir := t.TempDir()
	if _, ok := ReadProgress(dir); ok {
		t.Error("an update in an empty folder")
	}
	for step, want := range map[string]string{StepLoading: ResultFailed, StepInstalling: ResultFailed, StepRestarting: ResultSilent} {
		os.WriteFile(filepath.Join(dir, lockName), nil, 0o644)
		Progress{Version: "2.1.0", From: "2.0.0", Step: step, StartedMS: 1}.write(dir)
		if p, ok := ReadProgress(dir); !ok || p.Running() || p.Result != want || i18n.PackedKey(p.Error) != "err.update.interrupted" {
			t.Errorf("%s: %+v", step, p)
		}
	}
	os.WriteFile(filepath.Join(dir, progressName), []byte("{"), 0o644)
	if _, ok := ReadProgress(dir); ok {
		t.Error("a broken file is used")
	}
}

// Root may make private files only (umask 077): the web service must see the progress all the same.
func TestProgressIsReadable(t *testing.T) {
	u, _, _ := serve(t, "2.1.0")
	defer syscall.Umask(syscall.Umask(0o077))
	if err := u.Run(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]os.FileMode{"": 0o755, lockName: 0o644, progressName: 0o644} {
		if fi, err := os.Stat(filepath.Join(u.RunDir, name)); err != nil || fi.Mode().Perm() != want {
			t.Errorf("%q: %v, %v", name, fi.Mode(), err)
		}
	}
}
