package reflist

// reference.db holds the loaded list. It is never changed: a new list is built into
// a .part file, which the caller renames over the old one.

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	_ "adsbwatch/internal/sqlitedrv" // registers "sqlite"

	"adsbwatch/internal/i18n"
)

const (
	// FileName is the fixed name of the list next to adsbwatch.db.
	FileName = "reference.db"
	// PartName is the file a new list is built into.
	PartName = FileName + ".part"
	// DownloadPartName receives the raw download or upload before the import.
	DownloadPartName = "reflist-download.part"
	// downloadPartGlob matches the files of a load from several addresses.
	downloadPartGlob = "reflist-download-*.part"

	blockRows = 5000
	// The SQLite driver compiles a statement anew at every Exec, which takes longer
	// than the insert itself. Many rows per statement make the import much faster.
	statementRows = 50
	schemaVersion = 2
)

const schema = `CREATE TABLE list(
  hex TEXT PRIMARY KEY, registration TEXT NOT NULL, type_code TEXT NOT NULL, type_desc TEXT NOT NULL,
  operator TEXT NOT NULL, year INTEGER NOT NULL, military INTEGER NOT NULL, interesting INTEGER NOT NULL,
  pia INTEGER NOT NULL, ladd INTEGER NOT NULL) WITHOUT ROWID;
CREATE TABLE meta(pos INTEGER NOT NULL, source TEXT NOT NULL, loaded_ms INTEGER NOT NULL, lines_read INTEGER NOT NULL,
  lines_accepted INTEGER NOT NULL, lines_skipped INTEGER NOT NULL);
CREATE TABLE total(entries INTEGER NOT NULL);`

// schemaV1 is what lists of versions before 1.12.0 have: one source, its entries in meta.
const schemaV1 = 1

// Lines with the same hex are merged field by field: the first value that is not
// empty wins, and a "yes" flag in any of them counts.
const onConflict = `
ON CONFLICT(hex) DO UPDATE SET
 registration = CASE WHEN registration = '' THEN excluded.registration ELSE registration END,
 type_code = CASE WHEN type_code = '' THEN excluded.type_code ELSE type_code END,
 type_desc = CASE WHEN type_desc = '' THEN excluded.type_desc ELSE type_desc END,
 operator = CASE WHEN operator = '' THEN excluded.operator ELSE operator END,
 year = CASE WHEN year = 0 THEN excluded.year ELSE year END,
 military = max(military, excluded.military), interesting = max(interesting, excluded.interesting),
 pia = max(pia, excluded.pia), ladd = max(ladd, excluded.ladd)`

const entryColumns = `hex, registration, type_code, type_desc, operator, year, military, interesting, pia, ladd`

// upsert is the statement that inserts rows lines at once.
func upsert(rows int) string {
	values := strings.Repeat(",(?,?,?,?,?,?,?,?,?,?)", rows)
	return `INSERT INTO list VALUES` + values[1:] + onConflict
}

// Entry is a stored aircraft; it has the same fields as a cleaned line.
type Entry = Row

// SourceInfo says what one source (address or file) contributed to the list.
type SourceInfo struct {
	Source string `json:"source"` // address or file name
	TimeMs int64  `json:"time_ms"`
	Counts
}

// Source is one input of Build. The order of the sources is their precedence.
type Source struct {
	Name string // address or file name
	R    io.Reader
}

// Origin says where the loaded list comes from: its sources in order of precedence and
// the number of different aircraft in the list.
type Origin struct {
	Sources []SourceInfo `json:"origins"`
	Entries int          `json:"entries"`
}

// TimeMs is the time the list was built.
func (o Origin) TimeMs() int64 {
	var t int64
	for _, s := range o.Sources {
		if s.TimeMs > t {
			t = s.TimeMs
		}
	}
	return t
}

// openFile opens the SQLite file at path with the given URI parameters.
func openFile(path, params string) (*sql.DB, error) {
	esc := strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23").Replace(path)
	db, err := sql.Open("sqlite", "file:"+esc+"?"+params)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// builder writes entries in blocks of one transaction each.
type builder struct {
	db      *sql.DB
	tx      *sql.Tx
	args    []interface{} // lines not yet inserted
	pending int           // lines in the open transaction
}

func (b *builder) add(ctx context.Context, e Entry) error {
	if b.tx == nil {
		tx, err := b.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		b.tx = tx
	}
	b.args = append(b.args, e.Hex, e.Registration, e.TypeCode, e.TypeDesc, e.Operator, e.Year,
		e.Military, e.Interesting, e.PIA, e.LADD)
	b.pending++
	if b.pending%statementRows != 0 {
		return nil
	}
	return b.insert()
}

func (b *builder) insert() error {
	if len(b.args) == 0 {
		return nil
	}
	_, err := b.tx.Exec(upsert(len(b.args)/10), b.args...)
	b.args = b.args[:0]
	return err
}

func (b *builder) commit() error {
	if b.tx == nil {
		return nil
	}
	if err := b.insert(); err != nil {
		return err
	}
	err := b.tx.Commit()
	b.tx, b.pending = nil, 0
	return err
}

// Build reads the sources one after the other into a new file at partPath; for each
// aircraft and field the first source that has a value wins. It sleeps for pause after
// each block, so that a slow Pi keeps serving. progress (may be nil) gets the number of
// bytes read so far from all sources. Every source must be usable on its own (Parse). After
// an error partPath is removed.
func Build(ctx context.Context, srcs []Source, partPath string, timeMs int64,
	pause time.Duration, progress func(int64)) (result Origin, err error) {
	if err = removeDB(partPath); err != nil {
		return result, err
	}
	// Create the file first so that only the owner can read it.
	f, err := os.OpenFile(partPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return result, err
	}
	f.Close()
	defer func() {
		if err != nil {
			removeDB(partPath)
		}
	}()
	// No journal: a half-built file is thrown away anyway. It is synced at the end.
	db, err := openFile(partPath, "_pragma=journal_mode(OFF)&_pragma=synchronous(OFF)")
	if err != nil {
		return result, err
	}
	b := &builder{db: db}
	defer func() {
		if b.tx != nil {
			b.tx.Rollback()
		}
		db.Close()
	}()
	if _, err = db.ExecContext(ctx, schema); err != nil {
		return result, err
	}

	var before int64 // bytes of the sources already read
	var in *countingReader
	report := func() {
		if progress != nil {
			progress(before + in.n)
		}
	}
	for pos, src := range srcs {
		in = &countingReader{r: src.R}
		var counts Counts
		counts, err = Parse(in, func(e Row) error {
			if err := b.add(ctx, e); err != nil {
				return err
			}
			if b.pending < blockRows {
				return nil
			}
			if err := b.commit(); err != nil {
				return err
			}
			report()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(pause):
				return nil
			}
		})
		if err != nil {
			return result, namedSource(err, src.Name, len(srcs))
		}
		if err = b.commit(); err != nil {
			return result, err
		}
		report()
		before += in.n
		if err = ctx.Err(); err != nil {
			return result, err
		}
		if _, err = db.Exec(`INSERT INTO meta VALUES(?,?,?,?,?,?)`, pos, src.Name, timeMs,
			counts.Read, counts.Accepted, counts.Skipped); err != nil {
			return result, err
		}
		result.Sources = append(result.Sources, SourceInfo{Source: src.Name, TimeMs: timeMs, Counts: counts})
	}

	if err = db.QueryRow(`SELECT count(*) FROM list`).Scan(&result.Entries); err != nil {
		return result, err
	}
	if _, err = db.Exec(`INSERT INTO total VALUES(?)`, result.Entries); err != nil {
		return result, err
	}
	if _, err = db.Exec(`PRAGMA user_version = ` + strconv.Itoa(schemaVersion)); err != nil {
		return result, err
	}
	var check string
	if err = db.QueryRow(`PRAGMA quick_check`).Scan(&check); err != nil {
		return result, err
	}
	if check != "ok" {
		return result, i18n.E("err.reflist.damaged", "error", check)
	}
	if err = db.Close(); err != nil {
		return result, err
	}
	return result, syncFile(partPath)
}

// namedSource says which of several sources failed; with one source the error is as it is.
// A cancelled job is not about a source.
func namedSource(err error, name string, n int) error {
	var ie *i18n.Error
	if n < 2 || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || !errors.As(err, &ie) {
		return err
	}
	return i18n.E("err.reflist.source", "address", name, "error", err)
}

func syncFile(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	err = f.Sync()
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// removeDB removes a database file and a journal next to it, if there are any.
func removeDB(path string) error {
	for _, p := range []string{path + "-journal", path} {
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// CleanParts removes what an interrupted import left in dir. Other .part files are
// left alone: the database archive uses them too.
func CleanParts(dir string) error {
	names := []string{PartName, DownloadPartName}
	if more, err := filepath.Glob(filepath.Join(dir, downloadPartGlob)); err == nil {
		for _, p := range more {
			names = append(names, filepath.Base(p))
		}
	}
	for _, name := range names {
		if err := removeDB(filepath.Join(dir, name)); err != nil {
			return err
		}
	}
	return nil
}

// SchemaVersion is the version of reference.db this build creates.
func SchemaVersion() int { return schemaVersion }

// List is an opened reference.db. It is safe for concurrent use.
type List struct {
	db     *sql.DB
	lookup *sql.Stmt
	origin Origin
}

// Open opens a list for reading. A missing file gives an error matching fs.ErrNotExist.
func Open(path string) (*List, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	db, err := openFile(path, "mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	l := &List{db: db}
	var v int
	err = db.QueryRow(`PRAGMA user_version`).Scan(&v)
	switch {
	case err != nil:
	case v == schemaV1:
		var si SourceInfo
		err = db.QueryRow(`SELECT source, loaded_ms, lines_read, lines_accepted, lines_skipped, entries FROM meta`).
			Scan(&si.Source, &si.TimeMs, &si.Read, &si.Accepted, &si.Skipped, &l.origin.Entries)
		l.origin.Sources = []SourceInfo{si}
	case v == schemaVersion:
		err = readOrigin(db, &l.origin)
	default:
		err = errors.New("unknown version " + strconv.Itoa(v))
	}
	if err == nil {
		l.lookup, err = db.Prepare(`SELECT ` + entryColumns + ` FROM list WHERE hex = ?`)
	}
	if err != nil {
		db.Close()
		return nil, i18n.E("err.reflist.damaged", "error", err.Error())
	}
	return l, nil
}

func readOrigin(db *sql.DB, o *Origin) error {
	if err := db.QueryRow(`SELECT entries FROM total`).Scan(&o.Entries); err != nil {
		return err
	}
	rows, err := db.Query(`SELECT source, loaded_ms, lines_read, lines_accepted, lines_skipped FROM meta ORDER BY pos`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var si SourceInfo
		if err := rows.Scan(&si.Source, &si.TimeMs, &si.Read, &si.Accepted, &si.Skipped); err != nil {
			return err
		}
		o.Sources = append(o.Sources, si)
	}
	return rows.Err()
}

// Close closes the file.
func (l *List) Close() error {
	l.lookup.Close()
	return l.db.Close()
}

// Origin says where the list comes from.
func (l *List) Origin() Origin { return l.origin }

type scanner interface{ Scan(...interface{}) error }

func scanEntry(s scanner) (e Entry, err error) {
	err = s.Scan(&e.Hex, &e.Registration, &e.TypeCode, &e.TypeDesc, &e.Operator, &e.Year,
		&e.Military, &e.Interesting, &e.PIA, &e.LADD)
	return e, err
}

// Lookup returns the entry for a lower-case hex address. A read error counts as
// "not in the list".
func (l *List) Lookup(hex string) (Entry, bool) {
	e, err := scanEntry(l.lookup.QueryRow(hex))
	if err != nil {
		return Entry{}, false
	}
	return e, true
}
