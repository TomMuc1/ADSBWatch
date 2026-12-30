// Package acdb is the aircraft database (aircraft.db): type, description, wake category and
// country per ICAO hex address, looked up lazily at the receiver's PiAware database
// (http://<receiver>/db/…) and kept forever.
// The PiAware database only knows the type code (no registration/operator); richer
// entries (fields r, t, d, f, op) are used if a receiver provides them.
// readsb sends these values in aircraft.json itself; they arrive through Offer.
package acdb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"adsbwatch/internal/adsb"
	"adsbwatch/internal/i18n"
	"adsbwatch/internal/safe"
	"adsbwatch/internal/sqlitedrv" // registers "sqlite", too
	"adsbwatch/internal/swap"
)

const (
	statusOK      = "ok"
	statusUnknown = "unknown"
	recheckAfter  = 30 * 24 * time.Hour
	filesFor      = 24 * time.Hour // how long the files of the receiver are kept in memory
	retryAfter    = 10 * time.Minute
	reopenAfter   = time.Minute            // pause after a failure of the file
	requestGap    = 100 * time.Millisecond // at most ~10 requests/s
	queueSize     = 4096
	writeBlock    = 1000 // aircraft per transaction; mu is held only to copy them
	// FileName is the fixed name of the file next to adsbwatch.db.
	FileName = "aircraft.db"
)

var migrations = []string{
	`CREATE TABLE aircraft(
  hex TEXT PRIMARY KEY, registration TEXT, type_code TEXT, type_desc TEXT, icao_desc TEXT,
  wtc TEXT, operator TEXT, flags TEXT, country TEXT,
  status TEXT NOT NULL, first_seen_ms INTEGER, last_seen_ms INTEGER, fetched_ms INTEGER);
CREATE TABLE aircraft_history(
  hex TEXT NOT NULL, field TEXT NOT NULL, old_value TEXT, new_value TEXT, changed_ms INTEGER NOT NULL);
CREATE INDEX aircraft_history_hex ON aircraft_history(hex);
CREATE INDEX aircraft_registration ON aircraft(registration);`,
	// 1.3.0: what a loaded aircraft list adds. ref_fields names the columns that were
	// filled from the list, for example "registration,operator".
	`ALTER TABLE aircraft ADD COLUMN year INTEGER;
ALTER TABLE aircraft ADD COLUMN military INTEGER;
ALTER TABLE aircraft ADD COLUMN interesting INTEGER;
ALTER TABLE aircraft ADD COLUMN pia INTEGER;
ALTER TABLE aircraft ADD COLUMN ladd INTEGER;
ALTER TABLE aircraft ADD COLUMN ref_fields TEXT;`,
	// 2.0.0: the history of changed values was never read. meta says which list the aircraft have (SetApplied).
	`DROP TABLE aircraft_history;
CREATE TABLE meta(key TEXT PRIMARY KEY, value TEXT NOT NULL);`,
}

// Flag is a yes/no value that only an aircraft list knows.
type Flag int8

const (
	FlagUnknown Flag = iota
	FlagNo
	FlagYes
)

// column gives the database value: NULL, 0 or 1.
func (f Flag) column() interface{} {
	switch f {
	case FlagNo:
		return 0
	case FlagYes:
		return 1
	}
	return nil
}

func flagFromColumn(v sql.NullInt64) Flag {
	switch {
	case !v.Valid:
		return FlagUnknown
	case v.Int64 == 0:
		return FlagNo
	}
	return FlagYes
}

// nullIfZero stores "not known" as NULL.
func nullIfZero(v interface{}) interface{} {
	if v == 0 || v == "" {
		return nil
	}
	return v
}

// Info is what is known about one aircraft. Zero values mean "not known".
type Info struct {
	Hex          string
	Registration string
	TypeCode     string
	TypeDesc     string // long description if the source has one
	ICAODesc     string // e.g. L2J (land, 2 engines, jet)
	WTC          string // wake turbulence category L/M/H/J
	Operator     string
	Flags        string
	Country      string // ISO code from the hex block
	Status       string // "ok", "unknown" or "" (not yet looked up)

	// Only from a loaded aircraft list; the receiver never sends these.
	Year        int
	Military    Flag
	Interesting Flag
	PIA         Flag
	LADD        Flag
	RefFields   string // fields filled from the list, comma separated
}

// keepListValues copies the values that never come from the receiver.
func (in *Info) keepListValues(from Info) {
	in.Year, in.Military, in.Interesting = from.Year, from.Military, from.Interesting
	in.PIA, in.LADD, in.RefFields = from.PIA, from.LADD, from.RefFields
}

type rec struct {
	Info
	firstSeen, lastSeen, fetched int64
	dirty                        bool
	queued                       bool
	offered                      bool // data came with aircraft.json: no receiver lookup
	refChecked                   bool // the aircraft list was applied in this run
	retryAt                      time.Time
}

type prefixFile struct {
	entries  map[string]json.RawMessage
	children []string
}

type typeInfo struct {
	Desc string `json:"desc"`
	WTC  string `json:"wtc"`
}

// Stats describe the database for the settings and status pages.
type Stats struct {
	Total        int    `json:"total"`
	Unknown      int    `json:"unknown"`
	LastAddedMs  int64  `json:"last_added_ms"`
	Path         string `json:"path"`
	OK           bool   `json:"ok"`    // last receiver request worked (or none made yet)
	Error        string `json:"error"` // last request error
	ErrorSinceMs int64  `json:"error_since_ms"`
	FileError    string `json:"file_error,omitempty"` // why the file cannot be used now (packed)
}

// Lookup is the aircraft database. All methods are safe for concurrent use.
type Lookup struct {
	path    func() string
	baseURL func() string
	client  *http.Client
	flushEv time.Duration
	now     func() time.Time
	gap     time.Duration

	// io serialises the work on the file; mu guards the rest and is never held while the file is read or written: the
	// live page and the alarms ask every second. Lock order: io before mu. db and dbPath change only with both held.
	io        sync.Mutex
	mu        sync.Mutex
	db        *sql.DB
	dbPath    string
	cache     map[string]*rec
	queue     chan string
	lastErr   string
	errSince  time.Time
	lastFlush time.Time
	lastAdded int64
	ref       RefFunc // aircraft list, nil = none
	refGen    int     // counts SetReference calls
	fileErr   error   // of the last work on the file
	gone      bool    // the next start replaces the file (Discard)

	pmu      sync.Mutex // prefix/type caches (worker only, but Stats never touches them)
	prefixes map[string]*prefixFile
	types    map[string]typeInfo
	base     string    // address these were read from
	since    time.Time // when the first of them was read
	noData   time.Time // when it had no list of types, which means no data about aircraft at all

	stop chan struct{}
	done chan struct{}
}

// New creates the lookup. path returns the aircraft.db location (re-read at every flush, so
// a database path change takes effect without restart); baseURL returns the receiver's db
// folder URL, e.g. http://pi:8080/db/ (empty = no lookups). flushEvery is how often changes
// are written.
func New(path func() string, baseURL func() string, flushEvery time.Duration) *Lookup {
	return &Lookup{
		path: path, baseURL: baseURL, flushEv: flushEvery,
		client: &http.Client{Timeout: 5 * time.Second},
		now:    time.Now, gap: requestGap,
		cache: map[string]*rec{}, queue: make(chan string, queueSize),
		prefixes: map[string]*prefixFile{},
		stop:     make(chan struct{}), done: make(chan struct{}),
	}
}

// BaseFromReceiverURL derives the db folder from the aircraft.json URL
// (…/data/aircraft.json → …/db/). Returns "" for an unusable URL.
func BaseFromReceiverURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return ""
	}
	p := u.Path
	if i := strings.LastIndex(p, "/data/"); i >= 0 {
		p = p[:i]
	} else if i := strings.LastIndex(p, "/"); i >= 0 {
		p = p[:i]
	}
	u.Path = strings.TrimRight(p, "/") + "/db/"
	u.RawQuery, u.Fragment = "", ""
	return u.String()
}

// Start launches the lookup worker.
func (l *Lookup) Start() { go l.worker() }

func (l *Lookup) worker() {
	defer close(l.done)
	for {
		select {
		case <-l.stop:
			return
		case hex := <-l.queue:
			safe.Do("aircraft lookup", func() { l.process(hex) })
			select {
			case <-l.stop:
				return
			case <-time.After(l.gap):
			}
		}
	}
}

// Peek returns what is already known about hex without queuing a lookup or marking the
// address as seen (for re-evaluating old passes).
func (l *Lookup) Peek(hex string) Info {
	hex = strings.ToLower(strings.TrimSpace(hex))
	l.mu.Lock()
	defer l.mu.Unlock()
	if r := l.cache[hex]; r != nil {
		l.checkRef(r)
		return r.Info
	}
	if l.ref != nil && len(hex) == 6 { // not stored: what the list says, without keeping it
		r := &rec{Info: Info{Hex: hex, Country: CountryFromHex(hex)}}
		l.checkRef(r)
		return r.Info
	}
	return Info{Hex: hex}
}

// Get returns what is known about hex (never blocks on the network). Unknown or stale
// addresses are queued for lookup; the answer then appears in later calls.
func (l *Lookup) Get(hex string) Info {
	hex = strings.ToLower(strings.TrimSpace(hex))
	if len(hex) != 6 {
		return Info{Hex: hex}
	}
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	r := l.entry(hex, now)
	r.dirty = r.dirty || r.Status != ""
	stale := r.Status == "" || now.UnixMilli()-r.fetched > recheckAfter.Milliseconds()
	if stale && !r.queued && !now.Before(r.retryAt) {
		select {
		case l.queue <- hex:
			r.queued = true
		default: // queue full: try again on the next call
		}
	}
	return r.Info
}

// entry (mu held) returns the cache entry for hex, creating it, and marks it as seen.
func (l *Lookup) entry(hex string, now time.Time) *rec {
	r := l.cache[hex]
	if r == nil {
		r = &rec{Info: Info{Hex: hex, Country: CountryFromHex(hex)}, firstSeen: now.UnixMilli()}
		l.cache[hex] = r
	}
	r.lastSeen = now.UnixMilli()
	l.checkRef(r)
	return r
}

// InfoFromAircraft returns the database fields sent with an aircraft.json entry
// (readsb). ok is false without registration and type code.
func InfoFromAircraft(a adsb.Aircraft) (in Info, ok bool) {
	if a.Registration == "" && a.TypeCode == "" {
		return Info{}, false
	}
	in = Info{Registration: a.Registration, TypeCode: a.TypeCode, TypeDesc: a.TypeDesc, Operator: a.Operator}
	if a.DBFlags != nil {
		// PiAware notation: first character military, second interesting.
		flags := []byte("00")
		if *a.DBFlags&1 != 0 {
			flags[0] = '1'
		}
		if *a.DBFlags&2 != 0 {
			flags[1] = '1'
		}
		in.Flags = string(flags)
	}
	return in, true
}

// Offer stores data that is already known about hex. Empty fields never erase known
// values (list values stay list values). No receiver lookup is queued.
func (l *Lookup) Offer(hex string, in Info) {
	hex = strings.ToLower(strings.TrimSpace(hex))
	if len(hex) != 6 {
		return
	}
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	r := l.entry(hex, now)
	for _, c := range []struct {
		val   *string
		known string
		name  string
	}{
		{&in.Registration, r.Registration, "registration"}, {&in.TypeCode, r.TypeCode, "type_code"},
		{&in.TypeDesc, r.TypeDesc, "type_desc"}, {&in.ICAODesc, r.ICAODesc, ""}, {&in.WTC, r.WTC, ""},
		{&in.Operator, r.Operator, "operator"}, {&in.Flags, r.Flags, ""},
	} {
		if *c.val == "" && !hasRef(r.RefFields, c.name) {
			*c.val = c.known
		}
	}
	r.offered = true
	l.apply(r, in, true, now)
}

func (l *Lookup) process(hex string) {
	if l.dropIfOffered(hex) {
		return
	}
	base := ""
	if l.baseURL != nil {
		base = l.baseURL()
	}
	if base == "" {
		l.leave(hex)
		return
	}
	l.useBase(base)
	e, found, err := l.fetch(base, strings.ToUpper(hex))
	if err == errNoData {
		l.leave(hex)
		return
	}
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	r := l.cache[hex]
	if r == nil {
		return
	}
	r.queued = false
	if r.offered { // offered while the request was running
		return
	}
	if err != nil {
		r.retryAt = now.Add(retryAfter)
		l.lastErr = i18n.Pack(err) // translated when shown
		if l.errSince.IsZero() {
			l.errSince = now
		}
		return
	}
	l.lastErr, l.errSince = "", time.Time{}
	l.apply(r, e, found, now)
}

// leave asks for hex again later: there is nobody to ask now.
func (l *Lookup) leave(hex string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lastErr, l.errSince = "", time.Time{}
	if r := l.cache[hex]; r != nil {
		r.queued = false
		r.retryAt = l.now().Add(retryAfter)
	}
}

// useBase notes the address that is asked. Another one knows other files, and maybe the aircraft that the one
// before did not know: they are asked for again when they are seen next. After a day the files are read anew.
func (l *Lookup) useBase(base string) {
	l.pmu.Lock()
	changed := l.base != "" && l.base != base
	if now := l.now(); l.base != base || now.Sub(l.since) >= filesFor {
		l.base, l.since, l.prefixes, l.types, l.noData = base, now, map[string]*prefixFile{}, nil, time.Time{}
	}
	l.pmu.Unlock()
	if !changed {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, r := range l.cache {
		if r.Status == statusUnknown {
			r.fetched, r.dirty = 0, true
		}
	}
}

func (l *Lookup) dropIfOffered(hex string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	r := l.cache[hex]
	if r == nil || !r.offered {
		return false
	}
	r.queued = false
	return true
}

// apply (mu held) stores a lookup result.
// Receiver values win over list values; an empty receiver value leaves a list value.
func (l *Lookup) apply(r *rec, e Info, found bool, now time.Time) {
	ms := now.UnixMilli()
	prev := r.Info
	wasOK := prev.Status == statusOK
	if found {
		e.Status = statusOK
	} else {
		e.Status = statusUnknown
		e = Info{Status: statusUnknown}
	}
	e.Hex, e.Country = prev.Hex, prev.Country
	lost := mergeReceiver(&e, prev)
	if wasOK && !found {
		e = prev // a vanished entry never erases known data; only the check date moves
		lost = false
	}
	r.Info = e
	r.fetched, r.dirty = ms, true
	if prev.Status == "" {
		l.lastAdded = ms
	}
	if lost && l.ref != nil { // the receiver dropped a value: the list may fill it
		le, ok := l.ref(r.Hex)
		l.fillFromList(r, le, ok)
	}
}

// fetch walks the PiAware db files: <prefix>.json holds the remaining hex digits as keys and
// may list "children" (longer prefixes). A missing level-1 file falls back to level 2.
func (l *Lookup) fetch(base, hex string) (Info, bool, error) {
	types, err := l.loadTypes(base)
	if err != nil {
		return Info{}, false, err
	}
	for level := 1; level <= 5; level++ {
		bkey, dkey := hex[:level], hex[level:]
		pf, err := l.loadPrefix(base, bkey)
		if err != nil {
			return Info{}, false, err
		}
		if pf == nil { // 404
			if level == 1 {
				continue
			}
			return Info{}, false, nil
		}
		if raw, ok := pf.entries[dkey]; ok {
			var e struct {
				R  string `json:"r"`
				T  string `json:"t"`
				D  string `json:"d"`
				F  string `json:"f"`
				Op string `json:"op"`
			}
			if json.Unmarshal(raw, &e) != nil {
				return Info{}, false, nil
			}
			in := Info{Registration: e.R, TypeCode: e.T, TypeDesc: e.D, Flags: e.F, Operator: e.Op}
			if t, ok := types[e.T]; ok {
				in.ICAODesc, in.WTC = t.Desc, t.WTC
			}
			return in, true, nil
		}
		child := bkey + dkey[:1]
		has := false
		for _, c := range pf.children {
			if strings.EqualFold(c, child) {
				has = true
			}
		}
		if !has && level > 1 {
			return Info{}, false, nil
		}
		if !has && level == 1 {
			continue // level-1 file without a matching child: try level 2 directly
		}
	}
	return Info{}, false, nil
}

func (l *Lookup) get(u string) ([]byte, int, error) {
	resp, err := l.client.Get(u)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
		return nil, 404, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, resp.StatusCode, i18n.E("err.acdb.http", "code", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	return b, 200, err
}

func (l *Lookup) loadPrefix(base, key string) (*prefixFile, error) {
	l.pmu.Lock()
	defer l.pmu.Unlock()
	if pf, ok := l.prefixes[key]; ok {
		return pf, nil
	}
	b, code, err := l.get(base + key + ".json")
	if err != nil {
		return nil, err
	}
	if code == 404 {
		l.prefixes[key] = nil
		return nil, nil
	}
	m := map[string]json.RawMessage{}
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, i18n.E("err.acdb.file", "file", key+".json", "error", err.Error())
	}
	pf := &prefixFile{entries: m}
	if raw, ok := m["children"]; ok {
		json.Unmarshal(raw, &pf.children)
		delete(m, "children")
	}
	l.prefixes[key] = pf
	return pf, nil
}

// errNoData: the web server of the receiver has no data about aircraft. That says nothing about any of them.
var errNoData = errors.New("no aircraft data")

func (l *Lookup) loadTypes(base string) (map[string]typeInfo, error) {
	l.pmu.Lock()
	defer l.pmu.Unlock()
	if l.types != nil {
		return l.types, nil
	}
	if !l.noData.IsZero() && l.now().Sub(l.noData) < retryAfter {
		return nil, errNoData
	}
	b, code, err := l.get(base + "aircraft_types/icao_aircraft_types.json")
	if err != nil {
		return nil, err
	}
	if code != 200 {
		l.noData = l.now()
		return nil, errNoData
	}
	t := map[string]typeInfo{}
	if err := json.Unmarshal(b, &t); err != nil {
		return nil, i18n.E("err.acdb.types", "error", err.Error())
	}
	l.types = t
	return t, nil
}

// ---- persistence ----

func openDB(path string) (*sql.DB, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	if err := sqlitedrv.CheckRoom(path); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", "file:"+sqlitedrv.EscapePath(path)+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)")
	if err != nil {
		return nil, err
	}
	var v int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		db.Close()
		return nil, err
	}
	if v > len(migrations) {
		db.Close()
		return nil, i18n.E("err.acdb.newer", "path", path)
	}
	for ; v < len(migrations); v++ {
		tx, err := db.Begin()
		if err == nil {
			_, err = tx.Exec(migrations[v])
			if err == nil {
				_, err = tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, v+1))
			}
			if err == nil {
				err = tx.Commit()
			} else {
				tx.Rollback()
			}
		}
		if err != nil {
			db.Close()
			return nil, err
		}
	}
	os.Chmod(path, 0o600)
	shrink(db)
	return db, nil
}

// shrink compacts a file that is mostly empty, as it is after the history is gone. Without room for it the file
// stays as it is; the next start tries again.
func shrink(db *sql.DB) {
	var free, pages int
	if db.QueryRow(`PRAGMA freelist_count`).Scan(&free) != nil || db.QueryRow(`PRAGMA page_count`).Scan(&pages) != nil {
		return
	}
	if free > 256 && free > pages/2 {
		if _, err := db.Exec(`VACUUM`); err == nil {
			db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
		}
	}
}

// ensureOpen (io held) opens the file at the current path and loads it into the cache.
// A path change writes nothing here: Flush runs first and saves into the old file.
func (l *Lookup) ensureOpen() error {
	p := l.path()
	if l.db != nil && l.dbPath == p {
		return nil
	}
	if l.db != nil {
		if _, err := os.Stat(p); errors.Is(err, os.ErrNotExist) {
			esc := strings.NewReplacer("'", "''").Replace(p)
			if _, err := l.db.Exec(`VACUUM INTO '` + esc + `'`); err != nil {
				return i18n.E("err.acdb.copy", "path", p, "error", err.Error())
			}
		}
		l.setDB(nil, "")
	}
	db, err := openDB(p)
	if err != nil {
		return err
	}
	rows, err := db.Query(`SELECT hex, registration, type_code, type_desc, icao_desc, wtc, operator, flags, status, first_seen_ms, last_seen_ms, fetched_ms,
		year, military, interesting, pia, ladd, ref_fields FROM aircraft`)
	if err != nil {
		db.Close()
		return err
	}
	defer rows.Close()
	var stored []*rec
	for rows.Next() {
		var r rec
		var reg, tc, td, id, wtc, op, fl sql.NullString
		var fs, ls, fe sql.NullInt64
		var year, mil, interesting, pia, ladd sql.NullInt64
		var refFields sql.NullString
		if err := rows.Scan(&r.Hex, &reg, &tc, &td, &id, &wtc, &op, &fl, &r.Status, &fs, &ls, &fe,
			&year, &mil, &interesting, &pia, &ladd, &refFields); err != nil {
			db.Close()
			return err
		}
		r.Registration, r.TypeCode, r.TypeDesc, r.ICAODesc = reg.String, tc.String, td.String, id.String
		r.WTC, r.Operator, r.Flags = wtc.String, op.String, fl.String
		r.Country = CountryFromHex(r.Hex) // not the stored one: older versions knew fewer blocks
		r.firstSeen, r.lastSeen, r.fetched = fs.Int64, ls.Int64, fe.Int64
		r.Year, r.RefFields = int(year.Int64), refFields.String
		r.Military, r.Interesting = flagFromColumn(mil), flagFromColumn(interesting)
		r.PIA, r.LADD = flagFromColumn(pia), flagFromColumn(ladd)
		stored = append(stored, &r)
	}
	if err := rows.Err(); err != nil {
		db.Close()
		return err
	}
	l.mu.Lock()
	for _, r := range stored {
		if old := l.cache[r.Hex]; old != nil { // keep in-memory values newer than the file
			if old.fetched > r.fetched {
				continue
			}
			r.lastSeen = max64(r.lastSeen, old.lastSeen)
			r.queued = old.queued
		}
		l.cache[r.Hex] = r
	}
	l.mu.Unlock()
	l.setDB(db, p)
	return nil
}

// setDB (io held) replaces the open file (nil = none) and closes the one before.
func (l *Lookup) setDB(db *sql.DB, path string) {
	l.mu.Lock()
	old := l.db
	l.db, l.dbPath = db, path
	l.mu.Unlock()
	if old != nil {
		old.Close()
	}
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

// Load opens the file and reads it into memory (called once at start; errors only mean
// "database not reachable now", lookups keep working from memory).
func (l *Lookup) Load() error {
	l.io.Lock()
	defer l.io.Unlock()
	return l.noteFile(l.ensureOpen())
}

// noteFile keeps how the last work on the file has ended and returns it.
func (l *Lookup) noteFile(err error) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.fileErr = err
	return err
}

// Unusable returns why the file cannot be used now (nil = it can). A full disk is no fault of the file.
func (l *Lookup) Unusable() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if sqlitedrv.Full(l.fileErr) {
		return nil
	}
	return l.fileErr
}

// Tick writes pending changes when flushEvery has passed.
func (l *Lookup) Tick(now time.Time) error {
	l.mu.Lock()
	every := l.flushEv
	if l.fileErr != nil {
		every = min(every, reopenAfter)
	}
	due := l.lastFlush.IsZero() || now.Sub(l.lastFlush) >= every
	l.mu.Unlock()
	if !due {
		return nil
	}
	return l.Flush(now)
}

// Flush writes all changed entries.
func (l *Lookup) Flush(now time.Time) error {
	l.io.Lock()
	defer l.io.Unlock()
	return l.noteFile(l.flush(now))
}

func (l *Lookup) flush(now time.Time) error {
	l.mu.Lock()
	l.lastFlush = now
	gone := l.gone
	l.mu.Unlock()
	if gone {
		return nil
	}
	if l.db != nil && l.dbPath != l.path() {
		// Path changed: save into the old file first, then ensureOpen copies it to the new
		// place (if nothing is there yet). Never overwrites.
		if err := l.write(); err != nil {
			return err
		}
	}
	if err := l.ensureOpen(); err != nil {
		return err
	}
	return l.write()
}

// write (io held) writes the changed entries into the open file, writeBlock at a time.
func (l *Lookup) write() error {
	var dirty []*rec
	l.mu.Lock()
	for _, r := range l.cache {
		if r.dirty && r.Status != "" {
			dirty = append(dirty, r)
		}
	}
	l.mu.Unlock()
	for len(dirty) > 0 {
		block := dirty[:min(writeBlock, len(dirty))]
		dirty = dirty[len(block):]
		rows := make([]rec, len(block))
		l.mu.Lock()
		if l.gone {
			l.mu.Unlock()
			return nil
		}
		for i, r := range block {
			rows[i], r.dirty = *r, false
		}
		l.mu.Unlock()
		if err := writeRows(l.db, rows); err != nil {
			l.mu.Lock()
			for _, r := range block {
				r.dirty = true
			}
			l.mu.Unlock()
			return err
		}
	}
	return nil
}

func writeRows(db *sql.DB, rows []rec) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	st, err := tx.Prepare(`INSERT INTO aircraft(hex, registration, type_code, type_desc, icao_desc, wtc, operator, flags, country, status, first_seen_ms, last_seen_ms, fetched_ms,
 year, military, interesting, pia, ladd, ref_fields)
VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON CONFLICT(hex) DO UPDATE SET registration=excluded.registration, type_code=excluded.type_code, type_desc=excluded.type_desc,
 icao_desc=excluded.icao_desc, wtc=excluded.wtc, operator=excluded.operator, flags=excluded.flags, country=excluded.country,
 status=excluded.status, last_seen_ms=excluded.last_seen_ms, fetched_ms=excluded.fetched_ms,
 year=excluded.year, military=excluded.military, interesting=excluded.interesting, pia=excluded.pia,
 ladd=excluded.ladd, ref_fields=excluded.ref_fields`)
	if err != nil {
		return err
	}
	defer st.Close()
	for i := range rows {
		r := &rows[i]
		if _, err := st.Exec(r.Hex, r.Registration, r.TypeCode, r.TypeDesc, r.ICAODesc, r.WTC, r.Operator, r.Flags, r.Country, r.Status, r.firstSeen, r.lastSeen, r.fetched,
			nullIfZero(r.Year), r.Military.column(), r.Interesting.column(), r.PIA.column(), r.LADD.column(),
			nullIfZero(r.RefFields)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Stats counts entries in memory.
func (l *Lookup) Stats() Stats {
	l.mu.Lock()
	defer l.mu.Unlock()
	s := Stats{Path: l.path(), OK: l.lastErr == "", Error: l.lastErr, LastAddedMs: l.lastAdded}
	for _, r := range l.cache {
		switch r.Status {
		case statusOK:
			s.Total++
		case statusUnknown:
			s.Total++
			s.Unknown++
		}
	}
	if l.fileErr != nil {
		s.FileError = i18n.Pack(l.fileErr)
	}
	if !l.errSince.IsZero() {
		s.ErrorSinceMs = l.errSince.UnixMilli()
	}
	return s
}

// Close stops the worker, writes everything and closes the file.
func (l *Lookup) Close(now time.Time) error {
	select {
	case <-l.stop:
	default:
		close(l.stop)
	}
	err := l.Flush(now)
	l.io.Lock()
	defer l.io.Unlock()
	l.setDB(nil, "")
	return err
}

// Dir is the folder that holds aircraft.db.
func (l *Lookup) Dir() string { return filepath.Dir(l.path()) }

// CopyTo writes pending changes, then makes a consistent copy of the open file at dst. dst must not exist. The end
// of ctx stops it. Copying does not hold mu: the live page asks for the aircraft every second.
func (l *Lookup) CopyTo(ctx context.Context, dst string, now time.Time) error {
	if err := l.Flush(now); err != nil {
		return err
	}
	l.mu.Lock()
	open, path := l.db != nil, l.dbPath
	l.mu.Unlock()
	if !open {
		return i18n.E("err.acdb.not_open")
	}
	if _, err := os.Stat(dst); err == nil {
		return i18n.E("err.db.target_exists")
	}
	if err := sqlitedrv.Copy(ctx, path, dst); err != nil {
		swap.Remove(dst)
		return i18n.E("err.acdb.copy", "path", dst, "error", err)
	}
	return os.Chmod(dst, 0o600)
}

// Discard drops what is known and lets nothing more be written: the next start replaces the file.
func (l *Lookup) Discard() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.gone, l.cache = true, map[string]*rec{}
}

// Inspect says whether the file at path is an aircraft database this version can use. It
// reads only: nothing is created, changed or migrated.
func Inspect(path string) error {
	if _, err := os.Stat(path); err != nil {
		return err
	}
	db, err := sql.Open("sqlite", "file:"+sqlitedrv.EscapePath(path)+"?mode=ro&_pragma=busy_timeout(2000)")
	if err != nil {
		return i18n.E("err.acdb.not_ours")
	}
	defer db.Close()
	var v, n int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		return i18n.E("err.acdb.not_ours")
	}
	if v > len(migrations) {
		return i18n.E("err.acdb.newer", "path", filepath.Base(path))
	}
	if v == 0 || db.QueryRow(`SELECT count(*) FROM aircraft`).Scan(&n) != nil {
		return i18n.E("err.acdb.not_ours")
	}
	if v >= 3 && db.QueryRow(`SELECT count(*) FROM meta`).Scan(&n) != nil {
		return i18n.E("err.db.no_table", "table", "meta")
	}
	return nil
}
