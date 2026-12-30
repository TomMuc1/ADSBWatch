// Package backup builds the backup ZIP and puts databases and settings of a backup in place of the current ones
// (SPEC 8): everything is unpacked and checked first, then the service ends, and the next start exchanges the
// files that were uploaded (start.go). If one of them cannot be used, all previous ones come back.
package backup

import (
	"archive/zip"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"adsbwatch/internal/acdb"
	"adsbwatch/internal/config"
	"adsbwatch/internal/i18n"
	"adsbwatch/internal/reflist"
	"adsbwatch/internal/sqlitedrv"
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
	// MaxFiles is the most files of one restore.
	MaxFiles = 5
)

// maxSettings bounds config.json in a backup.
const maxSettings = 1 << 20

// CheckSpace refuses to restore in a folder that has no room for size bytes and SpareBytes more.
func CheckSpace(dir string, free func(string) (uint64, error), size uint64) error {
	return room(dir, free, size, "err.restore.no_space")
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

// Paths say where the files of a service are.
type Paths struct {
	Settings string // folder of config.json
	DB       string // overflight database; the other databases are next to it
}

// Dir is the folder of the databases, which takes the uploads.
func (p Paths) Dir() string { return filepath.Dir(p.DB) }

// File is the file of a kind.
func (p Paths) File(k Kind) string {
	switch k {
	case KindSettings:
		return filepath.Join(p.Settings, ConfigName)
	case KindOverflights:
		return p.DB
	case KindMetrics:
		return store.MetricsPath(p.DB)
	}
	return filepath.Join(p.Dir(), entryName[k])
}

// Prepared is a checked upload that has not replaced anything yet. Release or Discard ends it.
type Prepared struct {
	paths     Paths
	files     map[Kind]string // unpacked and checked files, next to the ones they replace
	settings  []byte          // config.json of the backup; its file is made by Release
	oldSchema bool            // the overflight database holds the values of metrics.db
}

// Replaces says what Release will replace.
func (p *Prepared) Replaces() []Kind {
	var out []Kind
	for _, k := range kinds {
		if p.files[k] != "" || k == KindMetrics && p.oldSchema {
			out = append(out, k)
		}
	}
	return out
}

// Has tells whether Release will replace k.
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

// Release lets the next start put the prepared files in place of the current ones; what was not uploaded
// stays. The service has to end now. merge makes the settings of the backup those of this device
// (config.Store.Import). An overflight database of 1.10.0 or older without a metrics.db empties that one and
// moves its values there when it is opened. On an error nothing is replaced and the files are gone.
func (p *Prepared) Release(merge func([]byte) ([]byte, error)) (err error) {
	defer func() {
		if err != nil {
			p.Discard()
		}
	}()
	if p.settings != nil {
		b, err := merge(p.settings)
		if err != nil {
			return fileError(ConfigName, err)
		}
		if err := writeFile(p.files[KindSettings], b, config.FileMode); err != nil {
			return fileError(ConfigName, i18n.E("err.restore.write", "error", err.Error()))
		}
	}
	return release(p.paths, p.Replaces())
}

// ReleaseEmpty lets the next start put an empty database in place of the one of kind k. The service has to
// end now.
func ReleaseEmpty(paths Paths, k Kind) error { return release(paths, []Kind{k}) }

// release frees the exchange for the next start; what has no new file gets an empty one.
func release(paths Paths, replaced []Kind) error {
	var files []string
	var err error
	for _, k := range replaced {
		f := paths.File(k)
		files = append(files, f)
		if _, e := os.Stat(f + swap.TmpSuffix); os.IsNotExist(e) && err == nil {
			err = writeFile(f+swap.TmpSuffix, nil, 0o600)
		}
	}
	if err == nil {
		err = swap.Marker(paths.Settings).Release(files)
	}
	if err != nil {
		for _, f := range files {
			swap.Remove(f + swap.TmpSuffix)
		}
		if sqlitedrv.Full(err) {
			return sqlitedrv.ErrFull
		}
		return i18n.E("err.restore.write", "error", err.Error())
	}
	return nil
}

func writeFile(path string, b []byte, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	if _, err = f.Write(b); err == nil && len(b) > 0 {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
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
// It unpacks and renames them in the folder of the databases and replaces nothing. A ZIP is only unpacked if
// there is room for all of it. Every database is read completely to find damage, which can take many minutes;
// ctx ends that. merge is the one for Release: settings it refuses are found out before that. The uploads are
// used up, also on an error.
func PrepareRestore(ctx context.Context, uploads []Upload, paths Paths, free func(string) (uint64, error), merge func([]byte) ([]byte, error)) (p *Prepared, err error) {
	dir := paths.Dir()
	defer func() {
		for _, u := range uploads {
			swap.Remove(u.Path) // renamed already if it was used; its log files are from looking at it
		}
	}()
	if len(uploads) > MaxFiles {
		return nil, i18n.E("err.restore.too_many", "n", len(uploads))
	}
	p = &Prepared{paths: paths, files: map[Kind]string{}}
	var unpacked []string
	defer func() {
		for _, f := range unpacked {
			swap.Remove(f) // like the uploads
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
		entries, size, err := entriesOf(&zr.Reader)
		if err != nil {
			return p, err
		}
		if err := CheckSpace(dir, free, size); err != nil {
			return p, err
		}
		for i, f := range entries {
			dst := filepath.Join(dir, fmt.Sprintf("%sz%d%s", uploadPrefix, i, uploadSuffix))
			unpacked = append(unpacked, dst)
			if err := extract(ctx, f, dst); err != nil {
				if ctx.Err() != nil {
					return p, i18n.E("err.restore.cancelled")
				}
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
	if p.settings != nil {
		if _, err := merge(p.settings); err != nil {
			return p, fileError(ConfigName, err)
		}
	}
	return p, p.examine(ctx)
}

// examine looks for damage in the databases.
func (p *Prepared) examine(ctx context.Context) error {
	for _, k := range dataKinds {
		f := p.files[k]
		if f == "" {
			continue
		}
		damage, err := store.CheckFile(ctx, f)
		os.Remove(f + "-wal") // empty, made by looking at it
		os.Remove(f + "-shm")
		switch {
		case ctx.Err() != nil:
			return i18n.E("err.restore.cancelled")
		case err != nil:
			return fileError(entryName[k], err)
		case damage != "":
			return fileError(entryName[k], i18n.E("err.restore.damaged", "error", damage))
		}
	}
	return ctx.Err()
}

// entriesOf returns the files of a ZIP, without folders and what macOS adds, and their size together
// unpacked, and checks their number. Their names are never used as paths.
func entriesOf(zr *zip.Reader) (out []*zip.File, total uint64, err error) {
	for _, f := range zr.File {
		if strings.HasSuffix(f.Name, "/") || f.Mode().IsDir() || macExtra(f.Name) {
			continue
		}
		if !f.Mode().IsRegular() {
			return nil, 0, i18n.E("err.restore.content", "name", shorten(f.Name))
		}
		if f.UncompressedSize64 > math.MaxInt64-total { // no real size
			return nil, 0, i18n.E("err.restore.not_zip")
		}
		total += f.UncompressedSize64
		out = append(out, f)
	}
	if len(out) > MaxFiles {
		return nil, 0, i18n.E("err.restore.too_many", "n", len(out))
	}
	return out, total, nil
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
	dst := p.paths.File(kind) + swap.TmpSuffix
	if kind == KindSettings {
		b, err := os.ReadFile(src)
		if err != nil {
			return fileError(name, i18n.E("err.restore.write", "error", err.Error()))
		}
		p.settings, p.files[kind] = b, dst
		return nil
	}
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
	case has["events"] && (has["q60"] || has["metrics"]): // version 2, or 1.x before its conversion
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
	if json.Unmarshal(config.TrimBOM(b), &doc) != nil {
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

// check looks at a recognised database before anything is replaced.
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

// extract writes one entry to a new file, never more than its size in the ZIP. The ZIP reader checks
// the checksum.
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
	r := ctxReader{ctx, rc}
	if _, err = io.CopyN(out, r, int64(f.UncompressedSize64)); err == nil {
		if _, err = r.Read(make([]byte, 1)); err == io.EOF { // checked by now
			err = nil
		} else if err == nil {
			err = zip.ErrFormat
		}
	} else if err == io.EOF {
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

// uploadName matches the names of uploads and their log files.
var uploadName = regexp.MustCompile(regexp.QuoteMeta(uploadSuffix) + `(-wal|-shm|-journal)?$`)

// Clean removes what an interrupted upload left next to the overflight database at dbPath. A database that was
// moved aside and has no successor is moved back (test versions of 2.0). Not while an exchange is under way.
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
		// *.dl.tmp, *.dl.tmp-journal: copies of a backup that was interrupted
		if !e.IsDir() && (strings.HasPrefix(n, uploadPrefix) && uploadName.MatchString(n) || strings.Contains(n, swap.TmpSuffix) || strings.HasPrefix(n, "backup-") && strings.Contains(n, ".dl.tmp")) {
			keep(os.Remove(filepath.Join(dir, n)))
		}
	}
	return first
}
