package store

import (
	"context"
	"database/sql"
	"math"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"adsbwatch/internal/einsatz"
	"adsbwatch/internal/figures"
	"adsbwatch/internal/i18n"
	"adsbwatch/internal/safe"
	"adsbwatch/internal/sqlitedrv"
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
	Full      bool      `json:"-"` // failing because the disk is full: reading works if Connected
	Writing   bool      `json:"-"` // a page has started a write that is still running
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
	full                   bool      // failing because the disk is full
	moveTry                time.Time // last attempt to finish a pending move (DB.MoveErr)
	convertTry             time.Time // last attempt to convert the figures of 1.x (convert.go)
	convertErr             error     // its error, nil after success
	converting             bool      // the conversion is running, w.io stays taken until it ends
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
	FlushOnRead time.Duration // 0 = reading never triggers a write (flushSoon)
	// EarlyFlushAt (0 = off) and EarlyFlushGap: the overflight file is also due when that many
	// positions wait and the last write attempt is at least EarlyFlushGap ago.
	EarlyFlushAt  int
	EarlyFlushGap time.Duration
	// MaxBuffered is how many positions (and overflights) wait at most while the database is unreachable.
	MaxBuffered int
	Now         func() time.Time // nil = time.Now (injectable for tests)
	// Damaged says that a check has found one of the files damaged (CheckFile): until that is over nothing
	// is deleted and no file is compacted; nil = never.
	Damaged func() bool
	// BeforeDelete, if set, is called once by DeleteOver before the first overflights go.
	BeforeDelete func()
	// Loc is the time zone of the settings: the days of the figures of 1.x start at its
	// midnight when they are converted (nil = time.Local).
	Loc func() *time.Location
	// House returns the house, if one is set; the distances in the track blocks refer to it.
	House func() (lat, lon float64, ok bool)
	// FormDay, if set, forms the rows per calendar day in the background (days.go; query.FormDay).
	FormDay FormDay
	// FormHour, if set, forms the extremes per hour in the same job (hourext.go; query.FormHour).
	FormHour FormHour

	// io serialises the work on the database files: writing, opening, closing, maintenance and the mission re-evaluation. mu guards the buffers and the state
	// and is never held while a write goes to disk, so Add, AddBlocks, AddAlarm, SystemEvent
	// and Status do not wait for the disk. Lock order: io before mu. db and mdb change only
	// with both held, so either lock is enough to read them; ids and reclassify belong to io,
	// everything else to mu.
	io          sync.Mutex
	mu          sync.Mutex
	figuresGen  atomic.Uint64 // counts the conversions of the figures of 1.x (Generation)
	db          *DB
	mdb         *DB                         // metrics.db: reception values and system events
	m           fileState                   // state of metrics.db; that of the overflight database is in the fields below
	queue       []*zone.Event               // one per overflight: its newest state and the positions not written yet
	waiting     map[uint64]*zone.Event      // the same by Pass.Key
	alarms      []AlarmRec                  // alarm log entries waiting for the next write
	blocks      map[blockKey]*figures.Block // blocks of the core v2 waiting for the next write (figures.go)
	countFrom   int64                       // start of counting for meta of metrics.db, UTC seconds (figures.go)
	weight      int                         // positions and overflights in queue
	dropped     int64
	droppedNew  int64 // dropped since last event entry
	ids         map[uint64]idRec
	sys         []sysEvent
	lastTry     time.Time
	lastAttempt time.Time // last Flush of any kind
	lastOK      time.Time // last successful Flush
	failing     bool
	failSince   time.Time
	full        bool   // failing because the disk is full
	lastErr     string // packed (i18n.Pack), translated when shown
	lastErrV    error
	pathShown   string
	bufAtFailed int
	recalcWG    sync.WaitGroup // running mission re-evaluations (tests wait on it)
	writing     chan struct{}  // the write a page has started (flushSoon), nil = none
	reclassify  bool           // the next open has to re-evaluate (see Reclassify)
	plain       atomic.Bool    // ended tracks are written in the quick form too (Close)
	// The next start replaces the file: nothing more is written to it (Discard).
	goneMain, goneMetrics bool
	ending                context.Context // over with Ending
	end                   context.CancelFunc

	// What a running write has taken out of the buffers (mu): still counted by Status and seen
	// by the readers of waiting data; put back in front of the buffers if the write fails.
	wSamples int
	wAlarms  []AlarmRec
	wSys     []sysEvent
	wBlocks  map[blockKey]*figures.Block
	deleting progress // DeleteOver
	days     *dayJob  // forms the rows per day (days.go), started by the first write
}

// NewWriter creates a Writer; call Flush once at start to open the database.
func NewWriter(path func() string) *Writer {
	ctx, cancel := context.WithCancel(context.Background())
	return &Writer{Path: path, ending: ctx, end: cancel, ids: map[uint64]idRec{}, FlushEvery: FlushEvery, FlushOnRead: FlushOnRead,
		EarlyFlushAt: EarlyFlushAt, EarlyFlushGap: EarlyFlushGap, MaxBuffered: MaxBuffered}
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
	met := w.m.failing || w.mdb == nil || w.m.convertTry.IsZero() || now.Sub(w.m.lastOK) >= w.FlushEvery
	w.mu.Unlock()
	if !main && !met {
		return nil
	}
	return w.flush(now, main, met, true)
}

// flushSoon starts writing buffered data in the background when a page reads the database: the
// page shows at once what is stored, the newest data is there a few seconds later. At most
// once per FlushOnRead, and not while the figures of 1.x are converted. It returns the running
// write (closed when done), nil if there is none. Never call it while holding w.mu.
func (w *Writer) flushSoon() <-chan struct{} { return w.startFlush(false) }

// startFlush is flushSoon; at once, it does not wait for FlushOnRead to pass.
func (w *Writer) startFlush(atOnce bool) <-chan struct{} {
	if w.FlushOnRead <= 0 && !atOnce {
		return nil
	}
	now := w.now()
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.writing != nil {
		return w.writing
	}
	pending := len(w.queue) > 0 || len(w.alarms) > 0 || len(w.sys) > 0
	if !pending || !atOnce && now.Sub(w.lastAttempt) < w.FlushOnRead || w.m.converting {
		return nil
	}
	done := make(chan struct{})
	w.writing = done
	safe.Go("write for a page", func() {
		defer func() {
			w.mu.Lock()
			w.writing = nil
			w.mu.Unlock()
			close(done)
		}()
		if err := w.Flush(now); err != nil {
			w.logf("write for a page: %v", err)
		}
	})
	return done
}

// flushIfPending is flushSoon for readers that need the newest data: it waits for the write.
func (w *Writer) flushIfPending() {
	if done := w.flushSoon(); done != nil {
		<-done
	}
}

// Newest is Current for what must not be missing: it writes what waits even if a page has just done so.
func (w *Writer) Newest() (*DB, error) {
	if done := w.startFlush(true); done != nil {
		<-done
	}
	// A write that was running may have begun before what is asked for came.
	if done := w.startFlush(true); done != nil {
		<-done
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.db == nil {
		return nil, ErrNoDB
	}
	return w.db, nil
}

func (w *Writer) damaged() bool { return w.Damaged != nil && w.Damaged() }

func (w *Writer) logf(f string, a ...any) {
	if w.Logf != nil {
		w.Logf(f, a...)
	}
}

func (w *Writer) sysEvent(now time.Time, level, msg string) {
	w.logf("Event [%s]: %s", level, i18n.Unpack(i18n.Default, msg))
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
	for i := range evs {
		w.enqueue(evs[i])
	}
	w.trimQueue()
}

// enqueue (w.mu held) adds an event. An open overflight sends one every second, mostly without a position to store,
// and only its newest state is ever written: that one replaces the state before.
func (w *Writer) enqueue(e zone.Event) {
	w.weight += len(e.Samples)
	if old := w.waiting[e.Pass.Key]; old != nil {
		old.Kind, old.Pass = e.Kind, e.Pass
		old.Samples = append(old.Samples, e.Samples...)
		return
	}
	e.Samples = slices.Clip(e.Samples) // the caller's; growing makes a copy
	if w.waiting == nil {
		w.waiting = map[uint64]*zone.Event{}
	}
	w.waiting[e.Pass.Key] = &e
	w.queue = append(w.queue, &e)
	w.weight++
}

// takeQueue (w.mu held) empties the queue and returns what was in it.
func (w *Writer) takeQueue() []*zone.Event {
	q := w.queue
	w.queue, w.waiting, w.weight = nil, nil, 0
	return q
}

// buffered (w.mu held) is the number of positions in the queue.
func (w *Writer) buffered() int { return w.weight - len(w.queue) }

// trimQueue (w.mu held) drops the oldest positions once the queue is over MaxBuffered; the overflights they belong to
// stay. It makes some room at once, so that it does not run every second.
func (w *Writer) trimQueue() {
	if w.weight <= w.MaxBuffered {
		return
	}
	goal := w.MaxBuffered - w.MaxBuffered/20
	for w.weight > goal {
		var first time.Time
		for _, e := range w.queue {
			if len(e.Samples) > 0 && (first.IsZero() || e.Samples[0].TS.Before(first)) {
				first = e.Samples[0].TS
			}
		}
		if first.IsZero() { // nothing but overflights
			break
		}
		cut, n := first.Add(time.Minute), 0
		for _, e := range w.queue {
			i := 0
			for i < len(e.Samples) && e.Samples[i].TS.Before(cut) && n < w.weight-goal {
				i, n = i+1, n+1
			}
			if i > 0 {
				e.Samples = slices.Clone(e.Samples[i:]) // a part of the slice would keep all in memory
			}
		}
		w.weight -= n
		w.dropped += int64(n)
		w.droppedNew += int64(n)
	}
	for len(w.queue) > 1 && w.weight > w.MaxBuffered {
		delete(w.waiting, w.queue[0].Pass.Key)
		w.queue[0] = nil
		w.queue = w.queue[1:]
		w.weight--
	}
}

// pendingSys returns the system events not stored yet, oldest first. Called with w.mu held.
func (w *Writer) pendingSys() []sysEvent {
	if len(w.wSys) == 0 {
		return w.sys
	}
	return append(append([]sysEvent(nil), w.wSys...), w.sys...)
}

// Status returns the current database state. It never waits for a write.
func (w *Writer) Status() WriterStatus {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := w.buffered() + w.wSamples
	path := w.pathShown
	if w.Path != nil && (w.failing || path == "") {
		path = w.Path() // while failing, show the configured target (it may be the reason)
	}
	var next time.Time
	if !w.lastOK.IsZero() && !w.failing {
		next = w.lastOK.Add(w.FlushEvery)
	}
	st := WriterStatus{NextFlush: next, OK: w.db != nil && !w.failing, Error: w.lastErr, Since: w.failSince, Buffered: n,
		Dropped: w.dropped, Path: path, Failing: w.failing, Connected: w.db != nil, Writing: w.writing != nil}
	if w.lastErrV != nil && path != "" && !w.full { // the shared state says which of the two files fails
		st.Error = i18n.Pack(i18n.E("err.db.in_file", "name", filepath.Base(path), "error", w.lastErrV))
	}
	st.Full = w.full || w.m.full && !w.failing
	// One state for both files (SPEC 9): metrics.db only speaks when the overflight database is fine.
	if w.m.failing && !w.failing {
		st.OK, st.Failing, st.Error, st.Since = false, true, w.m.err, w.m.since
	} else if w.m.failing && w.m.since.Before(st.Since) {
		st.Since = w.m.since
	}
	return st
}

// Unusable returns why the overflight database and metrics.db cannot be used now (nil = they can). A full disk is no
// fault of the file.
func (w *Writer) Unusable() (main, metrics error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.failing && !w.full {
		main = w.lastErrV
	}
	if w.m.failing && !w.m.full {
		metrics = w.m.errV
	}
	return main, metrics
}

// open opens the database and starts the mission re-evaluation for it in the background.
// Called with w.io held; the caller reports the move of reception values (moved).
func (w *Writer) open(path string) (*DB, error) {
	var db *DB
	var err error
	if w.Open != nil {
		db, err = w.Open(path)
	} else {
		db, err = Open(path)
	}
	if err == nil && db != nil {
		db.Logf, db.damaged, db.ending = w.logf, w.damaged, w.ending
		if w.reclassify {
			if e := invalidateEinsatz(db); e != nil {
				w.logf("mission re-evaluation: %v", e)
			} else {
				w.reclassify = false
			}
		}
		w.startRecalc(db, false)
		w.startPack(db)
		w.startPrepare(db)
	}
	return db, err
}

// Reclassify re-evaluates all stored passes in the background; call it after the aircraft
// data changed (aircraft list imported, removed or moved). Without an open database, or
// while the path was changed and the new one is not open yet, it happens at the next open.
func (w *Writer) Reclassify() {
	w.io.Lock()
	defer w.io.Unlock()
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
	safe.Go("mission re-evaluation", func() {
		defer w.recalcWG.Done()
		w.recalcEinsatz(db, force)
	})
}

// recalcEinsatz runs RecalcEinsatz on db over the writer's connection, one block per lock
// (w.io), and stops as soon as db is no longer the current database.
func (w *Writer) recalcEinsatz(db *DB, force bool) {
	n, changed, err := recalcPasses(db, force, w.Peek, func(fn func() error) error {
		w.io.Lock()
		defer w.io.Unlock()
		if w.db != db {
			return errStale
		}
		return fn()
	})
	if err == nil && n > 0 {
		w.SystemEvent(w.now(), "info", recalcEvent(n, changed))
		if changed > 0 { // their days are packed again
			w.io.Lock()
			if w.db == db {
				w.startPrepare(db)
			}
			w.io.Unlock()
		}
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
func (w *Writer) Flush(now time.Time) error { return w.flush(now, true, true, true) }

// OpenFiles is the first Flush at the start of the service. It leaves the figures of 1.x to the
// next Tick: converting them can take minutes on a Raspberry Pi 2, and the pages must answer.
func (w *Writer) OpenFiles(now time.Time) error { return w.flush(now, true, true, false) }

func (w *Writer) flush(now time.Time, main, met, convert bool) error {
	began := time.Now()
	w.io.Lock()
	defer w.io.Unlock()
	now = now.Add(time.Since(began).Truncate(time.Second)) // the maintenance can hold it for long
	w.mu.Lock()
	w.lastAttempt = now
	main, met = main && !w.goneMain, met && !w.goneMetrics
	w.mu.Unlock()
	path := w.Path()
	if old := w.db; old != nil && old.Path != path {
		// Path changed: hand over what is queued to the old database, then switch.
		if err := w.writeMain(now); err != nil {
			w.logf("database switch: could not write remaining data to the old database: %v", err)
		}
		w.mu.Lock()
		w.db = nil
		w.failing = false
		w.sysEvent(now, "info", i18n.PackKey("event.db_path_changed", "path", path))
		w.mu.Unlock()
		old.Close()
		w.ids = map[uint64]idRec{} // row ids belong to the old database
		main = true
	}
	if mp := MetricsPath(path); w.mdb != nil && w.mdb.Path != mp {
		// metrics.db moves along with the overflight database.
		if err := w.writeMetrics(); err != nil {
			w.logf("database switch: could not write remaining data to the old metrics.db: %v", err)
		}
		old := w.mdb
		w.mu.Lock()
		w.mdb = nil
		w.m.failing = false
		w.mu.Unlock()
		old.Close()
		met = true
	}
	var errMain, errMet error
	if main {
		errMain = w.flushMain(now, path)
	}
	if met {
		errMet = w.flushMetrics(now, MetricsPath(path), convert)
	}
	if errMain != nil {
		return errMain
	}
	return errMet
}

// flushMain and flushMetrics are called with w.io held and w.mu not held; they take w.mu
// only for the state, never across disk work.
func (w *Writer) flushMain(now time.Time, path string) error {
	if w.db == nil {
		w.mu.Lock()
		if w.failing && now.Sub(w.lastTry) < RetryEvery {
			err := w.lastErrV
			w.mu.Unlock()
			return err
		}
		w.lastTry = now
		w.mu.Unlock()
		db, err := w.open(path)
		if err != nil {
			w.mu.Lock()
			w.fail(now, err)
			w.mu.Unlock()
			return err
		}
		// A previous run may have ended without closing its passes.
		// Those stored for an alert only were never in the zone and have no times there.
		db.SQL.Exec(`UPDATE passes SET zone_leave_ts = last_ts WHERE zone_leave_ts IS NULL AND zone_enter_ts IS NOT NULL`)
		w.mu.Lock()
		w.moved(db)
		w.db, w.pathShown = db, path
		if !w.failing { // else "reachable again" follows, or the same failure
			w.sysEvent(now, "info", i18n.PackKey("event.db_opened", "path", path))
		}
		w.mu.Unlock()
		w.importLegacy()
	}
	w.mu.Lock()
	buffered := w.buffered()
	w.mu.Unlock()
	if err := w.writeMain(now); err != nil {
		db := w.db
		w.mu.Lock()
		if sqlitedrv.Full(err) { // reading goes on
			w.fail(now, err)
			w.mu.Unlock()
			return err
		}
		w.db = nil
		w.fail(now, err)
		w.mu.Unlock()
		db.Close()
		return err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.failing {
		w.failing = false
		w.sysEvent(now, "info", i18n.PackKey("event.db_back", "n", buffered))
		w.reportDropped(now)
	}
	w.lastErr, w.lastErrV, w.failSince, w.full = "", nil, time.Time{}, false
	w.lastOK = now
	w.startPrepare(w.db)
	return nil
}

func (w *Writer) flushMetrics(now time.Time, path string, convert bool) error {
	if w.mdb == nil {
		w.mu.Lock()
		if w.m.failing && now.Sub(w.m.lastTry) < RetryEvery {
			err := w.m.errV
			w.mu.Unlock()
			return err
		}
		w.m.lastTry = now
		w.mu.Unlock()
		open := OpenMetrics
		if w.OpenMetrics != nil {
			open = w.OpenMetrics
		}
		db, err := open(path)
		w.mu.Lock()
		if err != nil {
			w.failMetrics(now, err)
			err = w.m.errV
			w.mu.Unlock()
			return err
		}
		db.ending = w.ending
		w.mdb = db
		w.m.moveTry, w.m.convertTry = time.Time{}, time.Time{}
		w.mu.Unlock()
	}
	// A move that failed when the overflight database was opened comes first, so that the
	// events written below cannot take the ids of the moved ones.
	w.mu.Lock()
	retryMove := w.db != nil && w.db.MoveErr != nil && now.Sub(w.m.moveTry) >= RetryEvery
	if retryMove {
		w.m.moveTry = now
	}
	w.mu.Unlock()
	if retryMove {
		if err := w.db.FinishMove(w.mdb); err != nil {
			w.logf("moving reception values to metrics.db: %v", err)
		} else {
			w.mu.Lock()
			w.moved(w.db)
			w.mu.Unlock()
		}
	}
	if err := w.writeMetrics(); err != nil {
		db := w.mdb
		w.mu.Lock()
		if sqlitedrv.Full(err) {
			w.failMetrics(now, err)
			err = w.m.errV
			w.mu.Unlock()
			return err
		}
		w.mdb = nil
		w.failMetrics(now, err)
		err = w.m.errV
		w.mu.Unlock()
		db.Close()
		return err
	}
	w.mu.Lock()
	// After the write: the periods counted by version 2 are all in the file (they end the
	// conversion). A failed conversion is tried again after convertRetry. w.mu is free
	// meanwhile: it runs once after an update and can take minutes.
	if convert && (w.m.convertTry.IsZero() || (w.m.convertErr != nil && now.Sub(w.m.convertTry) >= convertRetry)) {
		w.m.converting = true
		w.mu.Unlock()
		res, err := w.mdb.ConvertOld(w.location(), now)
		w.mu.Lock()
		w.m.converting = false
		w.converted(now, res, err)
		w.figuresGen.Add(1) // the queries drop what they kept without the old figures
	}
	back := w.m.failing
	if back {
		w.m.failing = false
		w.sysEvent(now, "info", i18n.PackKey("event.metricsdb_back"))
	}
	w.m.err, w.m.errV, w.m.since, w.m.full = "", nil, time.Time{}, false
	w.m.lastOK = now
	if !w.m.convertTry.IsZero() { // the days are formed from the converted figures
		w.kickDays()
	}
	w.mu.Unlock()
	if back {
		if err := w.writeMetrics(); err != nil {
			w.logf("system event: %v", err)
		}
	}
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
		w.m.convertTry = time.Time{} // the moved values are figures of 1.x
	}
}

func (w *Writer) failMetrics(now time.Time, err error) {
	if sqlitedrv.Full(err) {
		w.m.errV, w.m.err, w.m.full = sqlitedrv.ErrFull, i18n.Pack(sqlitedrv.ErrFull), true
		if !w.m.failing {
			w.m.failing, w.m.since = true, now
			if !w.full { // one event for both files
				w.sysEvent(now, "error", i18n.PackKey("event.disk_full"))
			}
		}
		return
	}
	w.m.full = false
	w.m.errV = i18n.E("err.db.metrics_file", "error", err)
	w.m.err = i18n.Pack(w.m.errV)
	if !w.m.failing {
		w.m.failing, w.m.since = true, now
		w.sysEvent(now, "error", i18n.PackKey("event.metricsdb_unreachable", "error", err))
	}
}

func (w *Writer) fail(now time.Time, err error) {
	if w.full = sqlitedrv.Full(err); w.full {
		w.lastErr, w.lastErrV = i18n.Pack(sqlitedrv.ErrFull), sqlitedrv.ErrFull
		if !w.failing {
			w.failing, w.failSince = true, now
			if !w.m.full {
				w.sysEvent(now, "error", i18n.PackKey("event.disk_full"))
			}
		}
		return
	}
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

// reportDropped records how many positions the full buffer has lost. Called with w.mu held.
func (w *Writer) reportDropped(now time.Time) {
	if w.droppedNew > 0 {
		w.sysEvent(now, "warn", i18n.PackKey("event.buffer_full", "n", w.droppedNew))
		w.droppedNew = 0
	}
}

// writeMain stores the waiting passes and alarms in one transaction on the overflight
// database. Called with w.io held and w.mu not held: it takes them out of the buffers under
// w.mu and writes without it. On error they are put back in front of what was added
// meanwhile, and the buffer limits apply again (the oldest go first).
func (w *Writer) writeMain(now time.Time) error {
	w.mu.Lock()
	if !w.failing { // else once at the end, or these events would push out all others
		w.reportDropped(now)
	}
	queue, alarms := w.queue, w.alarms
	if len(queue) == 0 && len(alarms) == 0 {
		w.mu.Unlock()
		return nil
	}
	w.wSamples, w.wAlarms = w.buffered(), alarms
	w.takeQueue()
	w.alarms = nil
	w.mu.Unlock()

	err := w.storeMain(now, queue, alarms)

	w.mu.Lock()
	defer w.mu.Unlock()
	w.wSamples, w.wAlarms = 0, nil
	if err != nil {
		for _, e := range append(queue, w.takeQueue()...) {
			w.enqueue(*e)
		}
		w.trimQueue()
		w.alarms = append(alarms, w.alarms...)
		if n := len(w.alarms) - MaxAlarmQueue; n > 0 {
			w.alarms = w.alarms[n:]
		}
	}
	return err
}

// storeMain is the transaction of writeMain; it updates w.ids (guarded by w.io) on success.
func (w *Writer) storeMain(now time.Time, queue []*zone.Event, alarms []AlarmRec) error {
	tx, err := w.db.SQL.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	insPass, err := tx.Prepare(`INSERT INTO passes(hex, callsign, category, first_ts, last_ts, zone_enter_ts, zone_leave_ts,
		min_dist_m, min_height_m, max_height_m, emergency, squawks, position_count, registration, type_code, type_desc, operator, sources, einsatz, einsatz_grund, zone_inside_ms,
		h1_m, h2_m, h5_m, h10_m, h20_m, h50_m, h100_m, h200_m) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		return err
	}
	defer insPass.Close()
	updPass, err := tx.Prepare(`UPDATE passes SET callsign=?, category=?, first_ts=?, last_ts=?, zone_enter_ts=?, zone_leave_ts=?,
		min_dist_m=?, min_height_m=?, max_height_m=?, emergency=?, squawks=?, position_count=?, sources=?, einsatz=?, einsatz_grund=?, zone_inside_ms=?,
		h1_m=?, h2_m=?, h5_m=?, h10_m=?, h20_m=?, h50_m=?, h100_m=?, h200_m=?,
		registration=COALESCE(NULLIF(?,''), registration), type_code=COALESCE(NULLIF(?,''), type_code),
		type_desc=COALESCE(NULLIF(?,''), type_desc), operator=COALESCE(NULLIF(?,''), operator) WHERE id=?`)
	if err != nil {
		return err
	}
	defer updPass.Close()
	fresh := map[uint64]idRec{}
	tracks := make([]*passTrack, 0, len(queue))
	for _, e := range queue {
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
		var inside any // nil = never in the zone
		if !p.ZoneEnterTS.IsZero() {
			inside = p.ZoneInside.Milliseconds()
		}
		var lv [8]any
		for i, h := range p.Levels {
			lv[i] = nf(h)
		}
		rec, ok := w.ids[p.Key]
		if ok {
			res, err := updPass.Exec(ns(p.Callsign), ns(p.Category), ms(p.FirstTS), ms(p.LastTS), ms(p.ZoneEnterTS), ms(p.ZoneLeaveTS),
				p.MinDistM, nf(p.MinHeightM), nf(p.MaxHeightM), em, join(p.Squawks), p.PositionCount, ns(p.Sources), ns(ez), ns(ezWhy), inside, lv[0], lv[1], lv[2], lv[3], lv[4], lv[5], lv[6], lv[7], reg, typ, desc, op, rec.id)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				ok = false // row vanished (database replaced): create it again
			}
		}
		if !ok {
			res, err := insPass.Exec(p.Hex, ns(p.Callsign), ns(p.Category), ms(p.FirstTS), ms(p.LastTS), ms(p.ZoneEnterTS), ms(p.ZoneLeaveTS),
				p.MinDistM, nf(p.MinHeightM), nf(p.MaxHeightM), em, join(p.Squawks), p.PositionCount, ns(reg), ns(typ), ns(desc), ns(op), ns(p.Sources), ns(ez), ns(ezWhy), inside,
				lv[0], lv[1], lv[2], lv[3], lv[4], lv[5], lv[6], lv[7])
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
		tr := &passTrack{id: rec.id, closed: e.Kind == zone.Closed, pos: make([]Position, len(e.Samples))}
		for i, s := range e.Samples {
			tr.pos[i] = sampleRow(s)
		}
		tracks = append(tracks, tr)
	}
	var lat, lon float64
	if w.House != nil {
		lat, lon, _ = w.House()
	}
	if err := storeTracks(tx, tracks, w.plain.Load, lat, lon); err != nil {
		return err
	}
	if err := writeAlarmsTx(tx, alarms); err != nil {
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
	return nil
}

// writeMetrics stores the waiting reception values and system events in one transaction on
// metrics.db, like writeMain: called with w.io held and w.mu not held; on error they are put
// back (a block counted again meanwhile keeps the newer version) and the limits apply again.
func (w *Writer) writeMetrics() error {
	w.mu.Lock()
	sys, blocks, from := w.sys, w.blocks, w.countFrom
	if len(sys) == 0 && len(blocks) == 0 {
		w.mu.Unlock()
		return nil
	}
	w.sys, w.blocks = nil, nil
	w.wSys, w.wBlocks = sys, blocks
	w.mu.Unlock()

	err := w.storeMetrics(sys, blocks, from)

	w.mu.Lock()
	defer w.mu.Unlock()
	w.wSys, w.wBlocks = nil, nil
	if err != nil {
		w.sys = append(sys, w.sys...)
		if n := len(w.sys) - maxSysEvs; n > 0 {
			w.sys = w.sys[n:]
		}
		if blocks == nil {
			blocks = map[blockKey]*figures.Block{}
		}
		for k, b := range w.blocks {
			blocks[k] = b // newer than the one taken out
		}
		w.blocks = blocks
		w.trimBlocks()
	}
	return err
}

func (w *Writer) storeMetrics(sys []sysEvent, blocks map[blockKey]*figures.Block, countFrom int64) error {
	tx, err := w.mdb.SQL.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := writeSysTx(tx, sys); err != nil {
		return err
	}
	if err := writeWaitingBlocksTx(tx, blocks, countFrom); err != nil {
		return err
	}
	return tx.Commit()
}

func writeSysTx(tx *sql.Tx, sys []sysEvent) error {
	for _, e := range sys {
		if _, err := tx.Exec(`INSERT INTO events(ts, level, message) VALUES (?,?,?)`, e.ts.UnixMilli(), e.level, e.msg); err != nil {
			return err
		}
	}
	return nil
}

// Ending says that the service has little time left: a write that is running or follows leaves the
// dense form of the tracks to the next start, and compacting a file stops.
func (w *Writer) Ending() {
	w.plain.Store(true)
	w.end()
}

// Close makes a last attempt to write the queue and closes the database.
func (w *Writer) Close(now time.Time) error {
	w.Ending()
	w.mu.Lock()
	w.lastTry, w.m.lastTry = time.Time{}, time.Time{} // no pause after a failure: there is no later attempt
	writing := w.writing
	if w.db != nil {
		w.db.stopFill() // it holds w.io, and the service has only so much time to end
	}
	w.mu.Unlock()
	if writing != nil {
		<-writing
	}
	err := w.Flush(now)
	w.stopDays() // after the last write, which may wake it
	w.io.Lock()
	defer w.io.Unlock()
	w.mu.Lock()
	db, mdb := w.db, w.mdb
	w.db, w.mdb = nil, nil
	w.mu.Unlock()
	if db != nil {
		db.Close()
	}
	if mdb != nil {
		mdb.Close()
	}
	return err
}
