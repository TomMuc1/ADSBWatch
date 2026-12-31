package update

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"adsbwatch/internal/i18n"
)

const (
	packageFolder = "adsbwatch_installer" // the only folder in the package
	installerFree = 50 << 20              // pi/install.sh wants this much to be left
	stallAfter    = time.Minute           // without a byte the download has failed
	keepOutput    = 4 << 10
)

// Need is the free space an update takes for a while: the package, its files, those files again beside the installed
// ones, and what the installer wants to be left.
func (i Info) Need() uint64 { return uint64(i.Size) + 2*uint64(i.Unpacked) + installerFree }

// CheckSpace returns an error if there is too little free space for the update.
func (i Info) CheckSpace(free uint64) error {
	if free >= i.Need() {
		return nil
	}
	return i18n.E("err.update.space", "free", free>>20, "need", (i.Need()+1<<20-1)>>20)
}

// Updater loads a new version, checks it and starts its installer, as root (adsbwatchd update).
type Updater struct {
	Version string // the running program
	Repair  bool   // install the same version again, too
	RunDir  string // DefaultRunDir
	WorkDir string // only for this, emptied before and after; nobody else may write there
	Program string // the installed program: once it is another file, the new version is in its place
	Free    func(dir string) (uint64, error)
	// Install runs the installer of the new version and returns once that has ended. It is never interrupted: the
	// installer brings the version before back by itself.
	Install func(script string, out io.Writer) error
	Out     io.Writer // for people

	keys []ed25519.PublicKey // for tests, nil = Keys()
	p    Progress
	said time.Time // when the progress of the download was last written
}

// Run updates to a version, "" = the newest. ctx ends only the download. The error is one of i18n; an update that was
// cancelled returns context.Canceled.
func (u *Updater) Run(ctx context.Context, version string) error {
	if version != "" && !Valid(version) {
		return i18n.E("err.web.bad_input")
	}
	if err := os.MkdirAll(u.RunDir, 0o755); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(u.RunDir, lockName), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	defer lock.Close()
	// The web service looks in here, whatever the umask of root is.
	if err := errors.Join(os.Chmod(u.RunDir, 0o755), lock.Chmod(0o644)); err != nil {
		return err
	}
	// More than once: who looks whether an update runs holds the lock for a moment (unlocked).
	for n := 0; syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil; n++ {
		if n == 10 || !sleep(ctx, 50*time.Millisecond) {
			return i18n.E("err.update.running")
		}
	}
	cancelFile := filepath.Join(u.RunDir, cancelName)
	if version == "" { // in a terminal; what is there was meant for the one before
		os.Remove(cancelFile)
	} // else the helper has done that before it started this, and the user may have cancelled since
	defer os.Remove(cancelFile)
	u.p = Progress{Version: version, From: u.Version, Step: StepLoading, StartedMS: time.Now().UnixMilli()}
	if err := u.p.write(u.RunDir); err != nil {
		return err
	}
	result, err := u.run(ctx, version)
	u.p.EndedMS, u.p.Result, u.p.Error = time.Now().UnixMilli(), result, i18n.Pack(err)
	if result == ResultCancelled {
		u.p.Error = ""
	}
	if werr := u.p.write(u.RunDir); err == nil {
		err = werr
	}
	return err
}

func (u *Updater) run(ctx context.Context, version string) (result string, err error) {
	if err := os.RemoveAll(u.WorkDir); err != nil {
		return ResultFailed, err
	}
	if err := os.MkdirAll(u.WorkDir, 0o700); err != nil {
		return ResultFailed, err
	}
	defer os.RemoveAll(u.WorkDir)

	loading, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() { // ends with the download
		for sleep(loading, 200*time.Millisecond) {
			if u.cancelled() {
				cancel()
			}
		}
	}()
	info, err := u.load(loading, version)
	if err == nil && u.cancelled() {
		cancel()
	}
	if loading.Err() != nil {
		return ResultCancelled, context.Canceled
	}
	if err != nil {
		return ResultFailed, err
	}
	cancel()

	u.step(StepVerifying)
	script, err := u.unpack(info)
	if err != nil {
		return ResultFailed, err
	}
	return u.install(script)
}

func (u *Updater) cancelled() bool {
	_, err := os.Stat(filepath.Join(u.RunDir, cancelName))
	return err == nil
}

// sleep returns false if ctx has ended.
func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

var stepTexts = map[string]string{StepLoading: "Downloading", StepVerifying: "Checking", StepInstalling: "Installing", StepRestarting: "Starting the new version"}

// step notes the next step. That nobody can read it is no reason to stop.
func (u *Updater) step(name string) {
	u.p.Step = name
	u.p.write(u.RunDir)
	fmt.Fprintf(u.Out, "%s …\n", stepTexts[name])
}

func (u *Updater) packageFile() string { return filepath.Join(u.WorkDir, "package.tar.gz") }

// load finds out about the version and loads its package.
func (u *Updater) load(ctx context.Context, version string) (i Info, err error) {
	address := LatestURL()
	if version != "" { // maybe not the newest one any more
		address = releases + "/download/v" + version + "/" + FileName
	}
	b, err := get(ctx, address)
	if err != nil {
		return i, err
	}
	keys := u.keys
	if keys == nil {
		keys = Keys()
	}
	i, err = ReadWith(b, keys...)
	if err != nil || version != "" && i.Version != version {
		return i, i18n.E("err.update.invalid")
	}
	// A program that was built by hand cannot be compared; it is only replaced with --repair.
	if !Newer(i.Version, u.Version) && !(u.Repair && (i.Version == u.Version || !Valid(u.Version))) {
		return i, i18n.E("err.update.not_newer", "version", i.Version)
	}
	free, err := u.Free(u.WorkDir)
	if err != nil {
		return i, err
	}
	if err := i.CheckSpace(free); err != nil {
		return i, err
	}
	u.p.Version, u.p.Total = i.Version, i.Size
	fmt.Fprintf(u.Out, "ADSBWatch %s\n", i.Version)
	u.step(StepLoading)
	f, err := os.OpenFile(u.packageFile(), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return i, err
	}
	err = u.download(ctx, PackageURL(i.Version), f, i.Size)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return i, err
}

// download writes what is at address to w; it must have exactly size bytes.
func (u *Updater) download(ctx context.Context, address string, w io.Writer, size int64) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stall := time.AfterFunc(stallAfter, func() { cancel(errors.New("no more data")) })
	defer stall.Stop()
	failed := func(err error) error {
		if ue := (*url.Error)(nil); errors.As(err, &ue) {
			err = ue.Err // without the address
		}
		if cause := context.Cause(ctx); cause != nil {
			err = cause
		}
		return i18n.E("err.update.download", "error", err.Error())
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return err
	}
	r.Header.Set("User-Agent", "ADSBWatch")
	long := *client
	long.Timeout = 0 // as long as something arrives
	resp, err := long.Do(r)
	if err != nil {
		return failed(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return failed(fmt.Errorf("HTTP %d", resp.StatusCode))
	}
	body := io.LimitReader(resp.Body, size+1)
	buf := make([]byte, 64<<10)
	for {
		n, rerr := body.Read(buf)
		if n > 0 {
			stall.Reset(stallAfter)
			if _, err := w.Write(buf[:n]); err != nil {
				return err // e.g. the card is full
			}
			u.p.Done += int64(n)
			if now := time.Now(); now.Sub(u.said) >= 500*time.Millisecond {
				u.said = now
				u.p.write(u.RunDir)
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return failed(rerr)
		}
	}
	if u.p.Done != size {
		return i18n.E("err.update.package")
	}
	return nil
}

// unpack checks the package and unpacks what this computer needs of it. It returns the path of the installer.
func (u *Updater) unpack(i Info) (script string, err error) {
	f, err := os.Open(u.packageFile())
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	if hex.EncodeToString(h.Sum(nil)) != strings.ToLower(i.SHA256) {
		return "", i18n.E("err.update.package")
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	if err := unpack(f, u.WorkDir, i.Unpacked, otherProgram); err != nil {
		if errors.Is(err, errPackage) {
			fmt.Fprintln(u.Out, err)
			return "", i18n.E("err.update.package")
		}
		return "", err
	}
	script = filepath.Join(u.WorkDir, packageFolder, "install.sh")
	if fi, err := os.Lstat(script); err != nil || !fi.Mode().IsRegular() {
		return "", i18n.E("err.update.package")
	}
	os.Remove(u.packageFile()) // its room is needed
	return script, nil
}

// otherProgram reports whether a file of the package is our program for another kind of computer.
func otherProgram(name string) bool {
	arch, ok := map[string]string{"arm": "armhf", "arm64": "arm64"}[runtime.GOARCH]
	return ok && strings.HasPrefix(name, packageFolder+"/adsbwatchd_") && name != packageFolder+"/adsbwatchd_"+arch
}

// errPackage: the package holds something that does not belong there.
var errPackage = errors.New("unexpected content of the package")

// unpack writes the files of a .tar.gz to dir, at most limit bytes and without those that skip names. The package was
// signed by us; still nothing in it may lead out of dir: only folders and plain files below packageFolder are allowed.
func unpack(r io.Reader, dir string, limit int64, skip func(name string) bool) error {
	z, err := gzip.NewReader(r)
	if err != nil {
		return fmt.Errorf("%w: %v", errPackage, err)
	}
	left := limit
	for t := tar.NewReader(z); ; {
		h, err := t.Next()
		if err == io.EOF { // the end of the .gz, with its checksum, is still to come
			if _, err := io.Copy(io.Discard, io.LimitReader(z, 1<<20)); err != nil {
				return fmt.Errorf("%w: %v", errPackage, err)
			}
			return nil
		}
		if err != nil {
			return fmt.Errorf("%w: %v", errPackage, err)
		}
		name := strings.TrimSuffix(h.Name, "/")
		if path.Clean(name) != name || strings.Contains(name, `\`) || name != packageFolder && !strings.HasPrefix(name, packageFolder+"/") {
			return fmt.Errorf("%w: %q", errPackage, h.Name)
		}
		target := filepath.Join(dir, filepath.FromSlash(name))
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			continue
		case tar.TypeReg:
		default:
			return fmt.Errorf("%w: %q is neither a file nor a folder", errPackage, h.Name)
		}
		if left -= h.Size; h.Size < 0 || left < 0 {
			return fmt.Errorf("%w: too large", errPackage)
		}
		if skip(name) {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		mode := os.FileMode(0o644)
		if h.Mode&0o100 != 0 {
			mode = 0o755
		}
		f, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
		if errors.Is(err, os.ErrExist) {
			return fmt.Errorf("%w: %q twice", errPackage, h.Name)
		}
		if err != nil {
			return err
		}
		_, err = io.Copy(f, t)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, gzip.ErrChecksum) {
			return fmt.Errorf("%w: %v", errPackage, err)
		}
		if err != nil {
			return err
		}
	}
}

// install runs the installer. Whether it has worked is told by the program that is in its place afterwards, not only
// by the exit code: that is also an error if the new version only takes long to start.
func (u *Updater) install(script string) (result string, err error) {
	before, _ := os.Stat(u.Program)
	replaced := func() bool {
		now, err := os.Stat(u.Program)
		return err == nil && !os.SameFile(before, now)
	}
	u.step(StepInstalling)
	out := &tail{to: u.Out}
	ended := make(chan error, 1)
	go func() { ended <- u.Install(script, out) }()
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for running := true; running; {
		select {
		case err = <-ended:
			running = false
		case <-tick.C:
			if u.p.Step == StepInstalling && replaced() {
				u.step(StepRestarting)
			}
		}
	}
	if err == nil {
		return ResultDone, nil
	}
	u.p.Output = out.String()
	switch {
	case replaced():
		return ResultSilent, i18n.E("err.update.silent")
	case u.p.Step == StepRestarting:
		return ResultBack, i18n.E("err.update.back")
	}
	return ResultFailed, i18n.E("err.update.installer")
}

// tail passes on what is written and keeps the end of it. A terminal that has gone is no reason to stop.
type tail struct {
	to  io.Writer
	end []byte
}

func (t *tail) Write(b []byte) (int, error) {
	t.to.Write(b)
	t.end = append(t.end, b...)
	if n := len(t.end) - keepOutput; n > 0 {
		t.end = append([]byte(nil), t.end[n:]...)
	}
	return len(b), nil
}

func (t *tail) String() string {
	return strings.TrimSpace(strings.ToValidUTF8(string(t.end), ""))
}
