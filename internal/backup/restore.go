// Package backup builds the backup ZIP and puts databases and settings of a backup in place
// of the current ones (SPEC 8): everything is unpacked and checked first, only what was
// uploaded is replaced, and if one part cannot be, the ones already replaced are taken back.
package backup

import (
	"archive/zip"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"adsbwatch/internal/acdb"
	"adsbwatch/internal/i18n"
	"adsbwatch/internal/reflist"
	"adsbwatch/internal/store"
	"adsbwatch/internal/swap"
)

const (
	// DBName is the entry of the overflight database, whatever its file is called.
	DBName = "adsbwatch.db"
	// MetricsName is the entry of the reception values and system events (store.MetricsPath).
	// A backup of 1.10.0 or older has none: they are still in its overflight database.
	MetricsName = store.MetricsFileName
	// Received files are kept as restore<n>.part in the data folder (UploadPath).
	uploadPrefix, uploadSuffix = "restore", ".part"
	// MaxUpload is the most one restore may upload, all files together.
	MaxUpload = 1 << 30
	// MaxFiles is the most files of one restore.
	MaxFiles = 5
	// MinFreeBytes must be free in the data folder before a backup is restored.
	MinFreeBytes = reflist.MinFreeBytes
)

// maxSettings bounds config.json in a backup.
const maxSettings = 1 << 20

// maxUnpacked bounds the entries together (a variable for tests).
var maxUnpacked uint64 = 2 << 30

// Targets are the running databases.
type Targets struct {
	// Overflights and Aircraft put the file at src in place ("" = empty) and return where the
	// previous file is now; calling them with that path takes the replacement back.
	Overflights func(src string) (old string, err error)
	Metrics     func(src string) (old string, err error)
	Aircraft    func(src string) (old string, err error)
	// List puts the aircraft list in place, "" = none. It changes nothing if it fails.
	List func(src string) error
	// Settings checks the config.json of a backup and returns what puts it into effect; that
	// returns how to take it back. Without one in the upload it is not called.
	Settings func(data []byte) (apply func() (undo func() error, err error), err error)
	// Logf is optional.
	Logf func(format string, args ...interface{})
}

// CheckSpace refuses to work in a folder with too little free space.
func CheckSpace(dir string, free func(string) (uint64, error)) error {
	if free == nil {
		return nil
	}
	n, err := free(dir)
	if err != nil {
		return i18n.E("err.restore.write", "error", err.Error())
	}
	if n < MinFreeBytes {
		return i18n.E("err.reflist.no_space", "free", n>>20)
	}
	return nil
}

// Kind is what a restored file holds, recognised by its content.
type Kind string

// The kinds, in the order they are named to the user.
const (
	KindOverflights Kind = "overflights"
	KindMetrics     Kind = "metrics"
	KindAircraft    Kind = "aircraft"
	KindList        Kind = "list"
	KindSettings    Kind = "settings"
)

var kinds = []Kind{KindOverflights, KindMetrics, KindAircraft, KindList, KindSettings}

// entryName is the name of a kind in a backup ZIP and in the data folder.
var entryName = map[Kind]string{KindOverflights: DBName, KindMetrics: MetricsName, KindAircraft: acdb.FileName,
	KindList: reflist.FileName, KindSettings: ConfigName}

// lastSchemaWithValues is the last schema of the overflight database (1.10.0) that still
// holds the reception values and system events itself.
const lastSchemaWithValues = 7

// Prepared is a checked upload that has not replaced anything yet. Apply or Discard ends it.
type Prepared struct {
	dir       string
	files     map[Kind]string // unpacked and checked files
	oldSchema bool            // the overflight database holds the values of metrics.db
}

// Replaces says what Apply will replace.
func (p *Prepared) Replaces() []Kind {
	var out []Kind
	for _, k := range kinds {
		if p.files[k] != "" || k == KindMetrics && p.oldSchema {
			out = append(out, k)
		}
	}
	return out
}

// Has tells whether Apply will replace k.
func (p *Prepared) Has(k Kind) bool {
	for _, r := range p.Replaces() {
		if r == k {
			return true
		}
	}
	return false
}

// Discard removes the unpacked files that were not used.
func (p *Prepared) Discard() {
	for _, f := range p.files {
		swap.Remove(f) // gone already if it was used
	}
}

// Apply puts the prepared files in place of the current ones; what was not uploaded stays. On
// an error everything is as before. metrics.db goes first: an overflight database of 1.10.0
// or older without one empties it and moves its values there when it is opened.
func (p *Prepared) Apply(t Targets) error {
	defer p.Discard()
	var apply func() (func() error, error)
	if f := p.files[KindSettings]; f != "" && t.Settings != nil {
		data, err := os.ReadFile(f)
		if err != nil {
			return fileError(ConfigName, i18n.E("err.restore.write", "error", err.Error()))
		}
		if apply, err = t.Settings(data); err != nil {
			return fileError(ConfigName, err)
		}
	}

	var done []step // replaced already, the latest first
	var replaced []string
	var undo func() error
	fail := func(cause error) error {
		if undo != nil {
			if err := undo(); err != nil {
				cause = i18n.E("err.restore.rollback", "error", err)
			}
		}
		return takeBack(cause, done...)
	}
	for _, d := range []struct {
		kind    Kind
		replace func(string) (string, error)
	}{{KindMetrics, t.Metrics}, {KindOverflights, t.Overflights}, {KindAircraft, t.Aircraft}} {
		if !p.Has(d.kind) {
			continue
		}
		old, err := d.replace(p.files[d.kind])
		if err != nil {
			return fail(fileError(entryName[d.kind], err))
		}
		done = append([]step{{d.replace, old}}, done...)
		replaced = append(replaced, old)
	}
	if apply != nil {
		u, err := apply()
		if err != nil {
			return fail(fileError(ConfigName, err))
		}
		undo = u
	}
	if f := p.files[KindList]; f != "" {
		if err := t.List(f); err != nil {
			return fail(fileError(reflist.FileName, err))
		}
	}
	for _, old := range replaced {
		if old != "" {
			if err := swap.Remove(old); err != nil && t.Logf != nil {
				t.Logf("restore: %v", err)
			}
		}
	}
	return nil
}

type step struct {
	replace func(string) (string, error)
	old     string
}

// takeBack puts the previous files back after cause stopped the restore.
func takeBack(cause error, steps ...step) error {
	for _, s := range steps {
		newer, err := s.replace(s.old)
		if err != nil {
			return i18n.E("err.restore.rollback", "error", err)
		}
		if newer != "" {
			swap.Remove(newer)
		}
	}
	return cause
}

func fileError(name string, err error) error {
	return i18n.E("err.restore.file", "name", name, "error", err)
}

// Upload is one received file in the data folder; Name is only used in messages.
type Upload struct{ Path, Name string }

// UploadPath is where the i-th received file is kept in dir.
func UploadPath(dir string, i int) string {
	return filepath.Join(dir, fmt.Sprintf("%s%d%s", uploadPrefix, i, uploadSuffix))
}

// PrepareRestore recognises and checks the uploads: one backup ZIP or up to MaxFiles single files.
// It unpacks and renames them inside dir and replaces nothing. The uploads are used up, also
// on an error.
func PrepareRestore(ctx context.Context, uploads []Upload, dir string, free func(string) (uint64, error)) (p *Prepared, err error) {
	defer func() {
		for _, u := range uploads {
			os.Remove(u.Path) // renamed already if it was used
		}
	}()
	if err := CheckSpace(dir, free); err != nil {
		return nil, err
	}
	if len(uploads) > MaxFiles {
		return nil, i18n.E("err.restore.too_many", "n", len(uploads))
	}
	p = &Prepared{dir: dir, files: map[Kind]string{}}
	var unpacked []string
	defer func() {
		for _, f := range unpacked {
			os.Remove(f) // renamed already if it was used
		}
		if err != nil {
			p.Discard()
			p = nil
		}
	}()
	if len(uploads) == 1 && isZip(uploads[0].Path) {
		zr, err := zip.OpenReader(uploads[0].Path)
		if err != nil {
			return p, i18n.E("err.restore.not_zip")
		}
		defer zr.Close()
		entries, err := entriesOf(&zr.Reader)
		if err != nil {
			return p, err
		}
		for i, f := range entries {
			dst := filepath.Join(dir, fmt.Sprintf("%sz%d%s", uploadPrefix, i, uploadSuffix))
			unpacked = append(unpacked, dst)
			if err := extract(ctx, f, dst); err != nil {
				return p, fileError(shorten(f.Name), i18n.E("err.restore.write", "error", err.Error()))
			}
			if err := p.add(dst, f.Name); err != nil {
				return p, err
			}
		}
	} else {
		for _, u := range uploads {
			if err := p.add(u.Path, u.Name); err != nil {
				return p, err
			}
		}
	}
	if len(p.files) == 0 {
		return p, i18n.E("err.restore.empty")
	}
	return p, nil
}

// entriesOf returns the files of a ZIP, without folders and what macOS adds, and checks
// their number and sizes. Their names are never used as paths.
func entriesOf(zr *zip.Reader) ([]*zip.File, error) {
	var out []*zip.File
	var total uint64
	for _, f := range zr.File {
		if strings.HasSuffix(f.Name, "/") || f.Mode().IsDir() || macExtra(f.Name) {
			continue
		}
		if !f.Mode().IsRegular() {
			return nil, i18n.E("err.restore.content", "name", shorten(f.Name))
		}
		if f.UncompressedSize64 > maxUnpacked || total+f.UncompressedSize64 > maxUnpacked {
			return nil, i18n.E("err.reflist.file_too_large", "mb", maxUnpacked>>20)
		}
		total += f.UncompressedSize64
		out = append(out, f)
	}
	if len(out) > MaxFiles {
		return nil, i18n.E("err.restore.too_many", "n", len(out))
	}
	return out, nil
}

func macExtra(name string) bool {
	parts := strings.Split(name, "/")
	for _, part := range parts {
		if part == "__MACOSX" {
			return true
		}
	}
	base := parts[len(parts)-1]
	return base == ".DS_Store" || strings.HasPrefix(base, "._")
}

func isZip(path string) bool {
	head := fileHead(path, 4)
	return head == "PK\x03\x04" || head == "PK\x05\x06"
}

func fileHead(path string, n int) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	b := make([]byte, n)
	n, _ = io.ReadFull(f, b)
	return string(b[:n])
}

// add recognises the file at src, checks it and renames it to its place in the data folder.
func (p *Prepared) add(src, name string) error {
	name = shorten(name)
	if isZip(src) { // beside other files or inside a ZIP
		return i18n.E("err.restore.zip_alone")
	}
	kind, err := identify(src)
	if err != nil {
		return fileError(name, err)
	}
	if kind == "" {
		if strings.HasSuffix(strings.ToLower(name), ".zip") {
			return i18n.E("err.restore.not_zip")
		}
		return i18n.E("err.restore.content", "name", name)
	}
	if p.files[kind] != "" {
		return i18n.E("err.restore.duplicate", "name", name)
	}
	dst := filepath.Join(p.dir, entryName[kind]+swap.TmpSuffix)
	if err := swap.Remove(dst); err != nil {
		return fileError(name, i18n.E("err.restore.write", "error", err.Error()))
	}
	if err := os.Rename(src, dst); err != nil {
		return fileError(name, i18n.E("err.restore.write", "error", err.Error()))
	}
	p.files[kind] = dst
	return p.check(kind, dst)
}

// identify looks at the content of the file at path; "" means that it is no part of a
// backup.
func identify(path string) (Kind, error) {
	if fileHead(path, 16) == "SQLite format 3\x00" {
		return identifyDB(path)
	}
	return identifySettings(path)
}

func identifyDB(path string) (Kind, error) {
	// escaped like a URL: the path of the data folder may hold "?", "#" or "%"
	esc := strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23").Replace(path)
	db, err := sql.Open("sqlite", "file:"+esc+"?mode=ro&_pragma=busy_timeout(2000)")
	if err != nil {
		return "", i18n.E("err.db.not_sqlite")
	}
	defer db.Close()
	rows, err := db.Query(`SELECT name FROM sqlite_master WHERE type = 'table'`)
	if err != nil {
		return "", i18n.E("err.db.not_sqlite")
	}
	defer rows.Close()
	has := map[string]bool{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return "", i18n.E("err.db.not_sqlite")
		}
		has[n] = true
	}
	if rows.Err() != nil {
		return "", i18n.E("err.db.not_sqlite")
	}
	switch { // the order matters: old overflight databases hold metrics and events too
	case has["passes"]:
		return KindOverflights, nil
	case has["aircraft"]:
		return KindAircraft, nil
	case has["list"] && (has["total"] || has["meta"]):
		return KindList, nil
	case has["metrics"] && has["events"]:
		return KindMetrics, nil
	}
	return "", nil
}

// identifySettings accepts only a JSON object with the sections of config.json: anything
// else (an empty object, backup-state.json) would reset every setting.
func identifySettings(path string) (Kind, error) {
	if !strings.HasPrefix(strings.TrimLeft(fileHead(path, 512), "\ufeff \t\r\n"), "{") {
		return "", nil
	}
	f, err := os.Open(path)
	if err != nil {
		return "", i18n.E("err.restore.write", "error", err.Error())
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxSettings+1))
	if err != nil {
		return "", i18n.E("err.restore.write", "error", err.Error())
	}
	if len(b) > maxSettings {
		return "", i18n.E("err.reflist.file_too_large", "mb", maxSettings>>20)
	}
	var doc map[string]json.RawMessage
	if json.Unmarshal(b, &doc) != nil {
		return "", nil
	}
	for _, section := range []string{"receiver", "database", "zone"} {
		var o map[string]json.RawMessage
		if json.Unmarshal(doc[section], &o) != nil || o == nil {
			return "", nil
		}
	}
	return KindSettings, nil
}

// check looks at a recognised file before anything is replaced. The settings are checked by
// Apply.
func (p *Prepared) check(kind Kind, path string) error {
	name := entryName[kind]
	switch kind {
	case KindOverflights:
		switch fi := store.Inspect(path); {
		case fi.Valid && fi.Size > 0:
			p.oldSchema = fi.Schema <= lastSchemaWithValues
		case fi.Error != "":
			return i18n.E("err.restore.file", "name", name, "error", fi.Error)
		default:
			return fileError(name, i18n.E("err.db.not_ours"))
		}
	case KindMetrics:
		switch mi := store.InspectMetrics(path); {
		case mi.Valid:
		case mi.Error != "":
			return i18n.E("err.restore.file", "name", name, "error", mi.Error)
		default:
			return fileError(name, i18n.E("err.db.not_ours"))
		}
	case KindAircraft:
		if err := acdb.Inspect(path); err != nil {
			return fileError(name, err)
		}
	case KindList:
		l, err := reflist.Open(path)
		if err != nil {
			return fileError(name, err)
		}
		l.Close()
	}
	return nil
}

func shorten(s string) string {
	s = strings.ToValidUTF8(s, "?")
	if r := []rune(s); len(r) > 60 {
		return string(r[:60]) + "…"
	}
	return s
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// extract writes one entry to a new file. The ZIP reader checks length and checksum.
func extract(ctx context.Context, f *zip.File, dst string) error {
	if err := swap.Remove(dst); err != nil {
		return err
	}
	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer rc.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	n, err := io.Copy(out, io.LimitReader(ctxReader{ctx, rc}, int64(f.UncompressedSize64)+1))
	if err == nil && uint64(n) != f.UncompressedSize64 {
		err = zip.ErrFormat
	}
	if err == nil {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return err
}

// Clean removes what an interrupted restore or clear left next to the overflight database at
// dbPath. A database that was moved aside and has no successor is moved back.
func Clean(dbPath string) error {
	dir := filepath.Dir(dbPath)
	var first error
	keep := func(err error) {
		if err != nil && first == nil {
			first = err
		}
	}
	for _, p := range []string{dbPath, store.MetricsPath(dbPath), filepath.Join(dir, acdb.FileName), filepath.Join(dir, reflist.FileName)} {
		old := p + swap.OldSuffix
		if _, err := os.Stat(old); err != nil {
			continue
		}
		if _, err := os.Stat(p); os.IsNotExist(err) {
			keep(os.Rename(old, p))
		} else if err == nil {
			keep(swap.Remove(old))
		}
	}
	ents, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		keep(err)
	}
	for _, e := range ents {
		n := e.Name()
		// *.dl.tmp: copies of a backup that a power cut interrupted
		if !e.IsDir() && (strings.HasPrefix(n, uploadPrefix) && strings.HasSuffix(n, uploadSuffix) || strings.Contains(n, swap.TmpSuffix) || strings.HasPrefix(n, "backup-") && strings.HasSuffix(n, ".dl.tmp")) {
			keep(os.Remove(filepath.Join(dir, n)))
		}
	}
	return first
}
