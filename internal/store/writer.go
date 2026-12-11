package store

import (
	"database/sql"
	"math"
	"path/filepath"
	"sync"
	"time"

	"adsbwatch/internal/daily"
	"adsbwatch/internal/einsatz"
	"adsbwatch/internal/i18n"
	"adsbwatch/internal/safe"
	"adsbwatch/internal/zone"
)

const (
	// RetryEvery is the pause between reconnect attempts after a failure.
	RetryEvery = 30 * time.Second

	idKeep    = 15 * time.Minute // how long the Key→row mapping of a closed pass is kept (resume ≤ 10 min)
	maxSysEvs = 200
)

// WriterStatus is what the UI shows about the database.
type WriterStatus struct {
	OK        bool      `json:"ok"`
	Error     string    `json:"error,omitempty"`
	Since     time.Time `json:"-"` // failing since (zero when OK)
	Buffered  int       `json:"buffered"`
	Dropped   int64     `json:"dropped"`
	Path      string    `json:"path"`
	NextFlush time.Time `json:"-"` // when the next periodic write is due (zero = unknown)
	Failing   bool      `json:"-"`
	Connected bool      `json:"-"`
}

type idRec struct {
	id       int64
	closedAt time.Time // zero while open
}

// fileState is the write state of metrics.db.
type fileState struct {
	lastTry, lastOK, since time.Time
	failing                bool
	err                    string // packed
	errV                   error
	moveTry                time.Time // last attempt to finish a pending move (DB.MoveErr)
}

type sysEvent struct {
	ts         time.Time
	level, msg string
}

// Writer persists zone events. Add may be called from one goroutine while Flush runs in
// another. The database path is re-read on every Flush, so changing it needs no restart.
type Writer struct {
	Path func() string                    // current database path
	Logf func(format string, args ...any) // optional
	Open func(path string) (*DB, error)   // nil = Open (injectable for tests)
	// OpenMetrics opens metrics.db (nil = OpenMetrics, injectable for tests).
	OpenMetrics func(path string) (*DB, error)
	// Legacy is the phase-3 alarm file imported once into the table (empty = none).
	Legacy string
	// FlushEvery and FlushOnRead default to the platform values (platform_*.go); tests may set them.
	// Enrich returns registration, type code, type description, operator and PiAware flags
	// for a hex address (from the aircraft database); optional. Non-empty values are stored
	// in the pass; flags only feed the mission detection.
	Enrich func(hex string) (reg, typ, desc, op, flags string)
	// Peek is like Enrich but must not trigger lookups; used to re-evaluate old passes
	// (RecalcEinsatz) after every open. Optional.
	Peek        func(hex string) (reg, op, flags string)
	FlushEvery  time.Duration
	FlushOnRead time.Duration
	// EarlyFlushAt (0 = off) and EarlyFlushGap: the overflight file is also due when that many
	// positions wait and the last write attempt is at least EarlyFlushGap ago.
	EarlyFlushAt  int
	EarlyFlushGap time.Duration
	Now           func() time.Time // nil = time.Now (injectable for tests)
	// Daily is the counter of the figures per day; its changes are written to metrics.db
	// with the reception values and it is reset when metrics.db is cleared. Optional.
	Daily *daily.Counter

	mu          sync.Mutex
	db          *DB
	mdb         *DB       // metrics.db: reception values and system events
	m           fileState // state of metrics.db; that of the overflight database is in the fields below
	queue       []zone.Event
	alarms      []AlarmRec           // alarm log entries waiting for the next write
	metrics     []metricRow          // reception values waiting for the next write
	dayq        map[string]daily.Day // daily figures waiting for the next write, by date
	hexq        []daily.HexEntry     // aircraft of a day waiting for the next write
	slotq       map[int64]daily.Slot // slot figures waiting for the next write, by start (UTC seconds)
	slothexq    []daily.SlotHex      // aircraft of a slot waiting for the next write
	weight      int                  // sum of (samples+1) over queue
	dropped     int64
	droppedNew  int64 // dropped since last event entry
	ids         map[uint64]idRec
	sys         []sysEvent
	lastTry     time.Time
	lastAttempt time.Time // last Flush of any kind
	lastOK      time.Time // last successful Flush
	failing     bool
	failSince   time.Time
	lastErr     string // packed (i18n.Pack), translated when shown
	lastErrV    error
	pathShown   string
	bufAtFailed int
	recalcWG    sync.WaitGroup // running mission re-evaluations (tests wait on it)
	reclassify  bool           // the next open has to re-evaluate (see Reclassify)
}

// NewWriter creates a Writer; call Flush once at start to open the database.
func NewWriter(path func() string) *Writer {
	return &Writer{Path: path, ids: map[uint64]idRec{}, FlushEvery: FlushEvery, FlushOnRead: FlushOnRead,
		EarlyFlushAt: EarlyFlushAt, EarlyFlushGap: EarlyFlushGap}
}

// TickInterval is how often the owner should call Tick: often enough to retry after a
// failure (RetryEvery) and to honour a short FlushEvery.
func TickInterval() time.Duration {
	if FlushEvery < RetryEvery {
		return FlushEvery
	}
	return RetryEvery
}

func (w *Writer) now() time.Time {
	if w.Now != nil {
		return w.Now()
	}
	return time.Now()
}

// Tick writes a file when FlushEvery has passed since its last successful write, or when it
// is down (Flush itself rate-limits reconnects to RetryEvery). The overflight database and
// metrics.db are due independently, so an outage of one does not make the other write more often.
func (w *Writer) Tick(now time.Time) error {
	w.mu.Lock()
	main := w.failing || w.db == nil || now.Sub(w.lastOK) >= w.FlushEvery ||
		(w.EarlyFlushAt > 0 && w.weight >= w.EarlyFlushAt && now.Sub(w.lastAttempt) >= w.EarlyFlushGap)
	met := w.m.failing || w.mdb == nil || now.Sub(w.m.lastOK) >= w.FlushEvery
	w.mu.Unlock()
	if !main && !met {
		return nil
	}
	return w.flush(now, main, met)
}

// flushIfPending writes buffered data before a page reads the database, so history pages
// are current even with a long FlushEvery. Never call it while holding w.mu.
func (w *Writer) flushIfPending() {
	if w.FlushOnRead <= 0 {
		return
	}
	now := w.now()
	w.mu.Lock()
	pending := len(w.queue) > 0 || len(w.alarms) > 0 || len(w.sys) > 0
	recent := now.Sub(w.lastAttempt) < w.FlushOnRead
	w.mu.Unlock()
	if !pending || recent {
		return
	}
	if err := w.Flush(now); err != nil {
		w.logf("flush before query: %v", err)
	}
}

func (w *Writer) logf(f string, a ...any) {
	if w.Logf != nil {
		w.Logf(f, a...)
	}
}

func (w *Writer) sysEvent(now time.Time, level, msg string) {
	w.logf("Database [%s]: %s", level, i18n.Unpack(i18n.Default, msg))
	if len(w.sys) >= maxSysEvs {
		w.sys = w.sys[1:]
	}
	w.sys = append(w.sys, sysEvent{now, level, msg})
}

// Add queues events for the next Flush.
func (w *Writer) Add(evs []zone.Event) {
	if len(evs) == 0 {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, e := range evs {
		w.queue = append(w.queue, e)
		w.weight += len(e.Samples) + 1
	}
	for w.weight > MaxBuffered && len(w.queue) > 1 {
		old := w.queue[0]
		w.queue = w.queue[1:]
		w.weight -= len(old.Samples) + 1
		w.dropped += int64(len(old.Samples))
		w.droppedNew += int64(len(old.Samples))
	}
}

// Status returns the current database state.
func (w *Writer) Status() WriterStatus {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := 0
	for _, e := range w.queue {
		n += len(e.Samples)
	}
	path := w.pathShown
	if w.Path != nil && (w.failing || path == "") {
		path = w.Path() // while failing, show the configured target (it may be the reason)
	}
	var next time.Time
	if !w.lastOK.IsZero() {
		next = w.lastOK.Add(w.FlushEvery)
	}
	st := WriterStatus{NextFlush: next, OK: w.db != nil && !w.failing, Error: w.lastErr, Since: w.failSince, Buffered: n,
		Dropped: w.dropped, Path: path, Failing: w.failing, Connected: w.db != nil}
	if w.lastErrV != nil && path != "" { // the shared state says which of the two files fails
		st.Error = i18n.Pack(i18n.E("err.db.in_file", "name", filepath.Base(path), "error", w.lastErrV))
	}
	// One state for both files (SPEC 9): metrics.db only speaks when the overflight database is fine.
	if w.m.failing && !w.failing {
		st.OK, st.Failing, st.Error, st.Since = false, true, w.m.err, w.m.since
	} else if w.m.failing && w.m.since.Before(st.Since) {
		st.Since = w.m.since
	}
	return st
}

// open opens the database and starts the mission re-evaluation for it in the background.
func (w *Writer) open(path string) (*DB, error) {
	var db *DB
	var err error
	if w.Open != nil {
		db, err = w.Open(path)
	} else {
		db, err = Open(path)
	}
	if err == nil && db != nil {
		w.moved(db)
		if w.reclassify { // mu is held by Flush
			if e := invalidateEinsatz(db); e != nil {
				w.logf("mission re-evaluation: %v", e)
			} else {
				w.reclassify = false
			}
		}
		w.startRecalc(db, false)
	}
	return db, err
}

// Reclassify re-evaluates all stored passes in the background; call it after the aircraft
// data changed (aircraft list imported, removed or moved). Without an open database, or
// while the path was changed and the new one is not open yet, it happens at the next open.
func (w *Writer) Reclassify() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.db == nil || w.db.Path != w.Path() {
		w.reclassify = true
		return
	}
	if err := invalidateEinsatz(w.db); err != nil {
		w.logf("mission re-evaluation: %v", err)
	}
	w.startRecalc(w.db, true)
}

func (w *Writer) startRecalc(db *DB, force bool) {
	w.recalcWG.Add(1)
	safe.Go("Einsatz-Neubewertung", func() {
		defer w.recalcWG.Done()
		w.recalcEinsatz(db, force)
	})
}

// recalcEinsatz runs RecalcEinsatz on db over the writer's connection, one block per lock,
// and stops as soon as db is no longer the current database.
func (w *Writer) recalcEinsatz(db *DB, force bool) {
	n, changed, err := recalcPasses(db, force, w.Peek, func(fn func() error) error {
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.db != db {
			return errStale
		}
		return fn()
	})
	if err == nil && n > 0 {
		w.SystemEvent(w.now(), "info", recalcEvent(n, changed))
	}
	switch {
	case err == errStale:
		w.logf("mission re-evaluation aborted (database switched)")
	case err != nil:
		w.logf("mission re-evaluation: %v", err)
	case n > 0:
		w.logf("mission re-evaluated for %d passes", n)
	}
}

// Flush writes everything queued: passes and alarms in one transaction on the overflight
// database, reception values and system events in another on metrics.db. It opens (or
// reopens) each file as needed, but after a failure retries only every RetryEvery. Each file
// is written even if the other fails. The returned error is the last failure (that of the
// overflight database first); the data stays queued.
func (w *Writer) Flush(now time.Time) error { return w.flush(now, true, true) }

func (w *Writer) flush(now time.Time, main, met bool) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.lastAttempt = now
	path := w.Path()
	if w.db != nil && w.db.Path != path {
		// Path changed: hand over what is queued to the old database, then switch.
		if err := w.writeMain(now); err != nil {
			w.logf("database switch: could not write remaining data to the old database: %v", err)
		}
		w.db.Close()
		w.db = nil
		w.failing = false
		w.ids = map[uint64]idRec{} // row ids belong to the old database
		w.sysEvent(now, "info", i18n.PackKey("event.db_path_changed", "path", path))
		main = true
	}
	if mp := MetricsPath(path); w.mdb != nil && w.mdb.Path != mp {
		// metrics.db moves along with the overflight database.
		if err := w.writeMetrics(); err != nil {
			w.logf("database switch: could not write remaining data to the old metrics.db: %v", err)
		}
		w.mdb.Close()
		w.mdb = nil
		w.m.failing = false
		met = true
	}
	var errMain, errMet error
	if main {
		errMain = w.flushMain(now, path)
	}
	if met {
		errMet = w.flushMetrics(now, MetricsPath(path))
	}
	if errMain != nil {
		return errMain
	}
	return errMet
}

func (w *Writer) flushMain(now time.Time, path string) error {
	if w.db == nil {
		if w.failing && now.Sub(w.lastTry) < RetryEvery {
			return w.lastErrV
		}
		w.lastTry = now
		db, err := w.open(path)
		if err != nil {
			w.fail(now, err)
			return err
		}
		w.db, w.pathShown = db, path
		// A previous run may have ended without closing its passes.
		db.SQL.Exec(`UPDATE passes SET zone_leave_ts = last_ts WHERE zone_leave_ts IS NULL`)
		w.sysEvent(now, "info", i18n.PackKey("event.db_opened", "path", path))
		w.importLegacy()
	}
	buffered := 0
	for _, e := range w.queue {
		buffered += len(e.Samples)
	}
	if err := w.writeMain(now); err != nil {
		w.db.Close()
		w.db = nil
		w.fail(now, err)
		return err
	}
	if w.failing {
		w.failing = false
		w.sysEvent(now, "info", i18n.PackKey("event.db_back", "n", buffered))
	}
	w.lastErr, w.lastErrV, w.failSince = "", nil, time.Time{}
	w.lastOK = now
	return nil
}

func (w *Writer) flushMetrics(now time.Time, path string) error {
	if w.mdb == nil {
		if w.m.failing && now.Sub(w.m.lastTry) < RetryEvery {
			return w.m.errV
		}
		w.m.lastTry = now
		open := OpenMetrics
		if w.OpenMetrics != nil {
			open = w.OpenMetrics
		}
		db, err := open(path)
		if err != nil {
			w.failMetrics(now, err)
			return w.m.errV
		}
		w.mdb = db
		w.m.moveTry = time.Time{}
	}
	// A move that failed when the overflight database was opened comes first, so that the
	// events written below cannot take the ids of the moved ones.
	if w.db != nil && w.db.MoveErr != nil && now.Sub(w.m.moveTry) >= RetryEvery {
		w.m.moveTry = now
		if err := w.db.FinishMove(w.mdb); err != nil {
			w.logf("moving reception values to metrics.db: %v", err)
		} else {
			w.moved(w.db)
		}
	}
	if err := w.writeMetrics(); err != nil {
		w.mdb.Close()
		w.mdb = nil
		w.failMetrics(now, err)
		return w.m.errV
	}
	if w.m.failing {
		w.m.failing = false
		w.sysEvent(now, "info", i18n.PackKey("event.metricsdb_back"))
		if err := w.writeMetrics(); err != nil {
			w.logf("system event: %v", err)
		}
	}
	w.m.err, w.m.errV, w.m.since = "", nil, time.Time{}
	w.m.lastOK = now
	return nil
}

// moved reports the outcome of the move of reception values out of db (see Open).
func (w *Writer) moved(db *DB) {
	if db.MoveErr != nil {
		w.logf("moving reception values to metrics.db: %v (tried again later)", db.MoveErr)
		return
	}
	if db.Moved > 0 {
		w.sysEvent(w.now(), "info", i18n.PackKey("event.metrics_moved", "n", db.Moved))
		db.Moved = 0
	}
}

func (w *Writer) failMetrics(now time.Time, err error) {
	w.m.errV = i18n.E("err.db.metrics_file", "error", err)
	w.m.err = i18n.Pack(w.m.errV)
	if !w.m.failing {
		w.m.failing, w.m.since = true, now
		w.sysEvent(now, "error", i18n.PackKey("event.metricsdb_unreachable", "error", err))
	}
}

func (w *Writer) fail(now time.Time, err error) {
	w.lastErr, w.lastErrV = i18n.Pack(err), err
	if !w.failing {
		w.failing, w.failSince = true, now
		w.sysEvent(now, "error", i18n.PackKey("event.db_unreachable", "error", err))
	}
}

func ms(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UnixMilli()
}

func nf(p *float64) any {
	if p == nil || math.IsNaN(*p) {
		return nil
	}
	return *p
}

func ni(p *float64) any {
	if p == nil || math.IsNaN(*p) {
		return nil
	}
	return int64(math.Round(*p))
}

func ns(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func join(l []string) any {
	if len(l) == 0 {
		return nil
	}
	s := l[0]
	for _, x := range l[1:] {
		s += "," + x
	}
	return s
}

// writeMain stores the waiting passes and alarms in one transaction on the overflight
// database. On success they are removed from the queue; on error nothing is changed.
func (w *Writer) writeMain(now time.Time) error {
	if w.droppedNew > 0 {
		w.sysEvent(now, "warn", i18n.PackKey("event.buffer_full", "n", w.droppedNew))
		w.droppedNew = 0
	}
	if len(w.queue) == 0 && len(w.alarms) == 0 {
		return nil
	}
	tx, err := w.db.SQL.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	insPass, err := tx.Prepare(`INSERT INTO passes(hex, callsign, category, first_ts, last_ts, zone_enter_ts, zone_leave_ts,
		min_dist_m, min_height_m, max_height_m, emergency, squawks, position_count, registration, type_code, type_desc, operator, sources, einsatz, einsatz_grund) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		return err
	}
	defer insPass.Close()
	updPass, err := tx.Prepare(`UPDATE passes SET callsign=?, category=?, first_ts=?, last_ts=?, zone_enter_ts=?, zone_leave_ts=?,
		min_dist_m=?, min_height_m=?, max_height_m=?, emergency=?, squawks=?, position_count=?, sources=?, einsatz=?, einsatz_grund=?,
		registration=COALESCE(NULLIF(?,''), registration), type_code=COALESCE(NULLIF(?,''), type_code),
		type_desc=COALESCE(NULLIF(?,''), type_desc), operator=COALESCE(NULLIF(?,''), operator) WHERE id=?`)
	if err != nil {
		return err
	}
	defer updPass.Close()
	insPos, err := tx.Prepare(`INSERT OR IGNORE INTO positions(pass_id, ts, lat, lon, alt_baro_ft, alt_geom_ft, height_m, height_src,
		dist_m, gs_kt, track, vrate_fpm, squawk, rssi, src) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		return err
	}
	defer insPos.Close()

	fresh := map[uint64]idRec{}
	for _, e := range w.queue {
		p := e.Pass
		em := 0
		if p.Emergency {
			em = 1
		}
		var reg, typ, desc, op, flags string
		if w.Enrich != nil {
			reg, typ, desc, op, flags = w.Enrich(p.Hex)
		}
		ez, ezWhy := einsatz.Classify(einsatz.Input{Hex: p.Hex, Callsign: p.Callsign, Registration: reg, Operator: op,
			Flags: flags, Category: p.Category, Squawks: p.Squawks})
		rec, ok := fresh[p.Key]
		if !ok {
			rec, ok = w.ids[p.Key]
		}
		if ok {
			res, err := updPass.Exec(ns(p.Callsign), ns(p.Category), ms(p.FirstTS), ms(p.LastTS), ms(p.ZoneEnterTS), ms(p.ZoneLeaveTS),
				p.MinDistM, nf(p.MinHeightM), nf(p.MaxHeightM), em, join(p.Squawks), p.PositionCount, ns(p.Sources), ns(ez), ns(ezWhy), reg, typ, desc, op, rec.id)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				ok = false // row vanished (database replaced): create it again
			}
		}
		if !ok {
			res, err := insPass.Exec(p.Hex, ns(p.Callsign), ns(p.Category), ms(p.FirstTS), ms(p.LastTS), ms(p.ZoneEnterTS), ms(p.ZoneLeaveTS),
				p.MinDistM, nf(p.MinHeightM), nf(p.MaxHeightM), em, join(p.Squawks), p.PositionCount, ns(reg), ns(typ), ns(desc), ns(op), ns(p.Sources), ns(ez), ns(ezWhy))
			if err != nil {
				return err
			}
			if rec.id, err = res.LastInsertId(); err != nil {
				return err
			}
		}
		rec.closedAt = time.Time{}
		if e.Kind == zone.Closed {
			rec.closedAt = now
		}
		fresh[p.Key] = rec
		for _, s := range e.Samples {
			if _, err := insPos.Exec(rec.id, s.TS.UnixMilli(), s.Lat, s.Lon, ni(s.AltBaroFt), ni(s.AltGeomFt), nf(s.HeightM), ns(string(s.HeightSrc)),
				s.DistM, nf(s.GSKt), nf(s.Track), ni(s.VRateFpm), ns(s.Squawk), nf(s.RSSI), ns(s.Src)); err != nil {
				return err
			}
		}
	}
	if err := w.writeAlarmsTx(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	for k, v := range fresh {
		w.ids[k] = v
	}
	for k, v := range w.ids {
		if !v.closedAt.IsZero() && now.Sub(v.closedAt) > idKeep {
			delete(w.ids, k)
		}
	}
	w.queue, w.weight, w.alarms = nil, 0, nil
	return nil
}

// writeMetrics stores the waiting reception values and system events in one transaction on
// metrics.db. On success they are removed from the queue; on error nothing is changed.
func (w *Writer) writeMetrics() error {
	w.takeDaily()
	if len(w.metrics) == 0 && len(w.sys) == 0 && len(w.dayq) == 0 && len(w.hexq) == 0 &&
		len(w.slotq) == 0 && len(w.slothexq) == 0 {
		return nil
	}
	tx, err := w.mdb.SQL.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := w.writeMetricsTx(tx); err != nil {
		return err
	}
	if err := w.writeSysTx(tx); err != nil {
		return err
	}
	if err := w.writeDailyTx(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	w.metrics, w.sys, w.dayq, w.hexq = nil, nil, nil, nil
	w.slotq, w.slothexq = nil, nil
	return nil
}

func (w *Writer) writeSysTx(tx *sql.Tx) error {
	for _, e := range w.sys {
		if _, err := tx.Exec(`INSERT INTO events(ts, level, message) VALUES (?,?,?)`, e.ts.UnixMilli(), e.level, e.msg); err != nil {
			return err
		}
	}
	return nil
}

// Close makes a last attempt to write the queue and closes the database.
func (w *Writer) Close(now time.Time) error {
	w.mu.Lock()
	w.lastTry, w.m.lastTry = time.Time{}, time.Time{} // no pause after a failure: there is no later attempt
	w.mu.Unlock()
	err := w.Flush(now)
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.db != nil {
		w.db.Close()
		w.db = nil
	}
	if w.mdb != nil {
		w.mdb.Close()
		w.mdb = nil
	}
	return err
}
