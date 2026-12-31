package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"adsbwatch/internal/acdb"
	"adsbwatch/internal/adsb"
	"adsbwatch/internal/alarm"
	"adsbwatch/internal/backup"
	"adsbwatch/internal/config"
	"adsbwatch/internal/figures"
	"adsbwatch/internal/figures/count"
	"adsbwatch/internal/figures/query"
	"adsbwatch/internal/i18n"
	"adsbwatch/internal/logx"
	"adsbwatch/internal/metrics"
	"adsbwatch/internal/ownreceiver"
	"adsbwatch/internal/poller"
	"adsbwatch/internal/record"
	"adsbwatch/internal/reflist"
	"adsbwatch/internal/safe"
	"adsbwatch/internal/selection"
	"adsbwatch/internal/sqlitedrv"
	"adsbwatch/internal/store"
	"adsbwatch/internal/sysinfo"
	"adsbwatch/internal/tracker"
	"adsbwatch/internal/update"
	"adsbwatch/internal/web"
	"adsbwatch/internal/zone"
)

// errRestart: the service has ended to be started again at once, which exchanges files (backup.Start).
var errRestart = errors.New("restart")

// lockFolder keeps a second service away from the files in dir until this process ends or restarts. Where
// folders cannot be locked, it does nothing.
func lockFolder(dir string) (release func(), err error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err == syscall.EWOULDBLOCK {
		f.Close()
		return nil, fmt.Errorf("%s is in use by another adsbwatchd", dir)
	}
	return func() { f.Close() }, nil
}

// receiverMark is the mark in the reception curves for a finished job of our receiver; kind is "" where the job has
// not changed the reception. st is the state after it, err why there is none.
func receiverMark(action string, st ownreceiver.State, err error) (kind, text string) {
	const ours = "dump1090-aw"
	switch {
	case action == "remove":
		return store.MarkReceiver, i18n.PackKey("event.own_removed")
	case action == "enable" && err != nil:
		return store.MarkReceiver, i18n.PackKey("event.own_enabled")
	case action == "disable" && (err != nil || st.InUse == "none"):
		return store.MarkReceiver, i18n.PackKey("event.own_disabled")
	case action == "disable":
		return store.MarkReceiver, i18n.PackKey("mark.receiver", "receiver", st.InUse)
	case err != nil || st.InUse != ours:
		return "", ""
	case action == "enable" || action == "update":
		return store.MarkReceiver, i18n.PackKey("mark.receiver", "receiver", ours+" "+st.Installed)
	case action == "gain":
		return store.MarkGain, i18n.PackKey("mark.gain", "gain", st.Gain)
	}
	return "", ""
}

// cmdServe runs poller, tracker and the web server.
func cmdServe(args []string) (err error) {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	url := fs.String("url", defaultURL, "URL of aircraft.json (overrides the setting)")
	cfgDir := fs.String("config_dir", "", "folder containing config.json (default: the user's settings folder)")
	replay := fs.String("replay", "", "replay a recording (.ndjson) instead of polling the receiver")
	port := fs.Int("port", 8090, "web port (overrides the setting)")
	logDir := fs.String("log_dir", "", "folder for log files (default: the user's log folder)")
	logLevel := fs.String("log_level", "info", "log level: info or debug")
	runDir := fs.String("run_dir", "/run", "folder where our receiver and its helper keep their files")
	fs.Parse(args)
	ld := *logDir
	if ld == "" {
		d, err := logx.DefaultDir()
		if err != nil {
			return err
		}
		ld = d
	}
	closeLog, err := logx.Setup(ld, *logLevel)
	if err != nil {
		return fmt.Errorf("log: %w", err)
	}
	defer closeLog()
	defer func() {
		if err != nil && err != errRestart {
			log.Printf("stopped: %v", err) // main tells the system log, which not everybody looks into
		}
	}()
	log.Printf("adsbwatchd %s starting (log: %s, level %s)", version, ld, *logLevel)
	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })

	dir := *cfgDir
	if dir == "" {
		d, err := config.DefaultDir()
		if err != nil {
			return err
		}
		dir = d
	}
	unlock, err := lockFolder(dir)
	if err != nil {
		return err
	}
	defer unlock()
	// A restore or clear exchanges the files now, before anything uses them.
	cs, restored, err := backup.Start(dir, time.Now(), log.Printf)
	if err != nil {
		return fmt.Errorf("settings: %w", err)
	}
	problems := cs.Problems()
	for _, p := range problems {
		log.Printf("settings: invalid value in %s, replaced until the settings are saved: %v", config.FileName, p)
	}
	// A forgotten settings password: removed before anything is served (SPEC 4).
	pwReset, err := cs.ResetSettingsPassword()
	if err != nil {
		log.Printf("settings password reset: %v", err)
	}
	cfg := cs.Get()
	if !given["url"] {
		*url = cfg.Receiver.URL
	}
	if !given["port"] {
		*port = cfg.Web.Port
	}

	tr := tracker.New(tracker.Config{})
	// The time zone of the settings, kept: reading it again for every use would load the zone
	// data each time. The conversion of the figures of 1.x needs it.
	var tzLoc atomic.Pointer[time.Location]
	tzLoc.Store(cs.Get().Location())
	cs.Subscribe(func(old, n config.Config) { tzLoc.Store(n.Location()) })
	// Counter of the figures (SPEC 3, 8): it writes q60/q60_ac/q1 of metrics.db.
	fc := count.New()
	var pollEvery atomic.Int64 // poll interval in ns, for the counter
	pollEvery.Store(int64(cfg.Receiver.IntervalSec * float64(time.Second)))
	cs.Subscribe(func(old, n config.Config) {
		pollEvery.Store(int64(n.Receiver.IntervalSec * float64(time.Second)))
	})
	fc.Interval = func() time.Duration { return time.Duration(pollEvery.Load()) }
	var house atomic.Pointer[[2]float64]
	setHouse := func(c config.Config) {
		if h := c.House; h.Lat != nil && h.Lon != nil {
			house.Store(&[2]float64{*h.Lat, *h.Lon})
		} else {
			house.Store(nil)
		}
	}
	setHouse(cfg)
	cs.Subscribe(func(old, n config.Config) { setHouse(n) })
	fc.House = func() (float64, float64, bool) {
		if h := house.Load(); h != nil {
			return h[0], h[1], true
		}
		return 0, 0, false
	}
	h := func(s *adsb.Snapshot, recv time.Time) {
		tr.Update(s, recv)
		fc.FeedAircraft(s, recv)
	}
	var p *poller.Poller
	var source *ownreceiver.Source // nil with --url and --replay
	var recvStats *metrics.Receiver
	if *replay != "" {
		f, err := os.Open(*replay)
		if err != nil {
			return err
		}
		es, err := record.Read(f)
		f.Close()
		if err != nil {
			return err
		}
		p = poller.New(record.NewReplayFetcher(es), h)
	} else {
		if !given["url"] {
			source = ownreceiver.NewSource(*runDir, func() string { return cs.Get().Receiver.URL }, func(u string, moved bool) {
				if moved || p.Status().URL != u { // the poller may have found another address meanwhile
					log.Printf("receiver: reading %s", u)
					p.SetURL(u)
					fc.NewSource()
				}
				recvStats.Refresh()
			})
			*url = source.URL()
		}
		p = poller.NewHTTP(*url, h)
		p.Moved = fc.NewSource
		if source != nil {
			p.Exact = source.Ours
		}
		p.SetInterval(time.Duration(cfg.Receiver.IntervalSec * float64(time.Second)))
		cs.Subscribe(func(old, n config.Config) {
			if n.Receiver.URL != old.Receiver.URL {
				if source != nil {
					source.Refresh()
				} else {
					p.SetURL(n.Receiver.URL)
					fc.NewSource()
				}
			}
			if n.Receiver.IntervalSec != old.Receiver.IntervalSec {
				p.SetInterval(time.Duration(n.Receiver.IntervalSec * float64(time.Second)))
			}
		})
	}

	// In-memory copy of the newest alarms, used while the database is unreachable. The durable
	// log is the `alarms` table.
	proto := alarm.NewProtocol(1000)
	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", *port))
	if err != nil {
		return fmt.Errorf("port %d not available: %w", *port, err)
	}
	// Aircraft database (aircraft.db next to adsbwatch.db): type/country per hex, looked up at the receiver.
	ac := acdb.New(func() string { return filepath.Join(filepath.Dir(cs.DBPath()), acdb.FileName) },
		func() string {
			if source != nil && source.WithoutWeb() {
				return "" // only our receiver: nobody to ask
			}
			if u := p.Status().URL; u != "" && !strings.HasPrefix(u, "file:") {
				return acdb.BaseFromReceiverURL(u)
			}
			return acdb.BaseFromReceiverURL(cs.Get().Receiver.URL) // there are no such data next to a file
		}, store.FlushEvery)
	// What is known about downloads, free space and damage; needed before the databases are opened, which creates
	// those that are not there.
	bstate := &backup.StateFile{Path: filepath.Join(dir, backup.StateName)}
	_, dbErr := os.Stat(cs.DBPath())
	newVersion, err := bstate.Runs(version, dbErr == nil || bstate.Load().FirstStart != 0)
	if err != nil {
		log.Printf("version: %v", err)
	}
	if err := bstate.Started(time.Now()); err != nil {
		log.Printf("backup: %v", err)
	}
	gone, err := bstate.Look(backup.Paths{Settings: dir, DB: cs.DBPath()}, restored, time.Now())
	if err != nil {
		log.Printf("backup state: %v", err)
	}
	if err := ac.Load(); err != nil {
		log.Printf("aircraft database: %v (polling continues in memory)", err)
	}
	ac.Start()
	// Aircraft list (reference.db next to aircraft.db): fills in what the receiver lacks.
	// Opened before the database writer, so that the first re-evaluation sees it.
	var wr *store.Writer
	var refs *reflist.Manager
	refs = reflist.NewManager(reflist.Options{
		Dir:  ac.Dir,
		Free: store.FreeBytes,
		Logf: log.Printf,
		Changed: func(ctx context.Context, loaded bool) {
			n := applyReference(ctx, ac, refs, loaded)
			if err := ac.Flush(time.Now()); err != nil {
				log.Printf("aircraft database: %v", err)
				return
			}
			if ctx.Err() != nil {
				return // the next start goes on (finishList)
			}
			wr.Reclassify()
			if err := ac.SetApplied(refs.State().ID()); err != nil {
				log.Printf("aircraft database: %v", err)
			}
			log.Printf("aircraft list: %d aircraft changed", n)
		},
	})
	listErr := refs.OpenExisting()
	if listErr != nil {
		log.Printf("aircraft list: %v", i18n.Unpack(i18n.Default, i18n.Pack(listErr)))
	}
	if refs.State().Loaded {
		ac.SetReference(refs.Lookup)
	}
	// Database writer (SPEC 8): a missing database never stops the service. It opens the
	// database only after the aircraft database is loaded: opening starts the mission
	// re-evaluation of old passes, which needs Peek.
	wr = store.NewWriter(cs.DBPath)
	wr.Logf = log.Printf
	wr.Damaged = func() bool { return bstate.Load().Damage.Any() }
	fc.Stored = func(ts, span int64) (*figures.Block, error) { return storedBlock(wr, ts, span) }
	wr.Loc = tzLoc.Load
	wr.House = fc.House
	wr.FormDay = query.FormDay
	wr.FormHour = query.FormHour
	wr.Enrich = func(hex string) (string, string, string, string, string) {
		in := ac.Get(hex)
		d := in.TypeDesc
		if d == "" {
			d = in.ICAODesc
		}
		return in.Registration, in.TypeCode, d, in.Operator, in.MissionFlags()
	}
	wr.Peek = func(hex string) (string, string, string) {
		in := ac.Peek(hex)
		return in.Registration, in.Operator, in.MissionFlags()
	}
	if err := wr.OpenFiles(time.Now()); err != nil {
		log.Printf("database: %v (the service keeps running and buffers)", err)
	}
	// The counter goes on with the periods written at the last stop, if they are still running.
	if bs, err := wr.LoadOpen(time.Now()); err != nil {
		log.Printf("figures: %v", err)
	} else {
		fc.Resume(bs)
	}
	wr.StartCounting(time.Now())
	if newVersion {
		// Not waited for: the conversion after an update from 1.x can keep the file busy.
		safe.Go("mark", func() { wr.AutoMark(time.Now(), store.MarkVersion, i18n.PackKey("mark.version", "version", version)) })
	}
	if restored != nil {
		reportRestore(wr, bstate, restored)
		// Only new aircraft data changes what is known about the overflights: those of another Pi would lose
		// what is known about aircraft this one has never seen.
		if restored.Has(backup.KindList) || restored.Has(backup.KindAircraft) && (!restored.Cleared || refs.State().Loaded) {
			if c, err := refs.Claim(); err == nil {
				c.Finish(true)
			}
		}
	}
	if listErr == nil { // else the aircraft keep what they have from it, and the settings show the error
		finishList(ac, refs)
	}
	for _, name := range gone {
		wr.SystemEvent(time.Now(), "error", i18n.PackKey("event.db_missing", "name", name))
	}
	acEvent := unusableEvent(acdb.FileName, wr.SystemEvent)
	acEvent(ac.Unusable())
	listEvent := unusableEvent(reflist.FileName, wr.SystemEvent)
	listEvent(refs.Unusable())
	if pwReset {
		log.Printf("settings password removed (%s)", config.ResetPasswordFile)
		wr.SystemEvent(time.Now(), "info", i18n.PackKey("event.settings_password_reset"))
	}
	if len(problems) > 0 { // the count only: the messages may name mail addresses
		wr.SystemEvent(time.Now(), "warn", i18n.PackKey("event.settings_invalid", "n", len(problems)))
	}
	dbBytes := func() uint64 {
		a, _ := store.FileSize(cs.DBPath())
		b, _ := store.FileSize(store.MetricsPath(cs.DBPath()))
		return uint64(a + b)
	}
	// Values for the reception page: stats.json and receiver.json next to aircraft.json,
	// status.json at the root of the same server.
	recvStats = metrics.NewReceiver(func() string { return p.Status().URL })
	recvStats.OnFile = func(src string, body []byte, at time.Time) {
		if err := fc.Feed(count.Source(src), body, at); err != nil {
			logx.Debugf("figures: %s: %v", src, err)
		}
	}
	sys := sysinfo.NewSystem() // load, temperature, ... of this computer (Linux only)
	own := ownreceiver.NewControl(*runDir)
	own.House = fc.House
	own.Targets = func() (string, bool) { c := cs.Get(); return c.PushLine(), c.Push != nil }
	own.Push() // a backup may have been restored
	// Not at every start: a location set by hand in the receiver stays.
	if restored.Has(backup.KindSettings) {
		own.Locate()
	}
	own.Finished = func(j ownreceiver.Job) {
		log.Printf("receiver: %s has ended, worked: %v", j.Action, j.OK())
		if source != nil {
			source.Refresh()
		}
		recvStats.Refresh()
		if key, ok := map[string]string{"enable": "event.own_enabled", "disable": "event.own_disabled", "remove": "event.own_removed"}[j.Action]; !j.OK() {
			wr.SystemEvent(time.Now(), "warn", i18n.PackKey("event.own_failed"))
		} else if ok {
			wr.SystemEvent(time.Now(), "info", i18n.PackKey(key))
		}
		if j.OK() {
			st, err := own.State()
			if kind, text := receiverMark(j.Action, st, err); kind != "" {
				wr.AutoMark(time.Now(), kind, text)
			}
		}
	}
	cs.Subscribe(func(old, n config.Config) {
		same := func(a, b *float64) bool { return a == b || a != nil && b != nil && *a == *b }
		if !same(old.House.Lat, n.House.Lat) || !same(old.House.Lon, n.House.Lon) {
			own.Locate()
		}
		if old.PushLine() != n.PushLine() || old.Push == nil && n.Push != nil {
			own.Push()
		}
	})
	machine := zone.New()
	var unfinished atomic.Int64 // first minute not stored completely, written by the tick loop
	var inZone atomic.Int32     // aircraft in the zone, written by the tick loop, read by /api/status
	sigs, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, end := context.WithCancel(sigs)
	defer end()
	var restarting atomic.Bool
	updates := &update.Checker{Version: version, Schemas: schemas(), Enabled: func() bool { return cs.Get().Update.Daily },
		Load: func() update.Memory { return bstate.Load().Update },
		Save: func(m update.Memory) {
			if err := bstate.Update(func(s *backup.State) { s.Update = m }); err != nil {
				log.Printf("update: %v", err)
			}
		}}
	updateDir := filepath.Join(*runDir, filepath.Base(update.DefaultRunDir))
	pages := &web.Server{Ctx: ctx, Update: updates, UpdateDir: updateDir, UpdateFree: func() (uint64, error) { return store.FreeBytes("/var") }, Restored: restored, Paths: func() backup.Paths { return backup.Paths{Settings: dir, DB: cs.DBPath()} },
		Restart: func(kinds []backup.Kind, cleared bool) {
			var gone backup.Result // what waits for these files belongs to the previous ones
			gone.Kinds = kinds
			if !cleared { // if the new files turn out to be unusable, the previous ones come back
				if err := wr.OpenFiles(time.Now()); err != nil {
					log.Printf("write before a restore: %v", err)
				}
			}
			wr.Discard(gone.Has(backup.KindOverflights), gone.Has(backup.KindMetrics))
			if gone.Has(backup.KindAircraft) {
				ac.Discard()
			}
			log.Printf("restarting to replace %v", kinds)
			restarting.Store(true)
			end()
		},
		Tracker: tr, Poller: p, Config: cs, BackupState: bstate, Alarms: proto, OwnReceiver: own, WithoutWeb: func() bool { return source != nil && source.WithoutWeb() }, Direct: func() bool { return source != nil && source.Ours() && source.URL() != cs.Get().Receiver.URL }, Lookup: ac.Get, RefList: refs, RefCopy: refs.CopyTo, Free: store.FreeBytes, DBBytes: dbBytes,
		ACStats: ac.Stats, ACCopy: func(ctx context.Context, dst string) error { return ac.CopyTo(ctx, dst, time.Now()) }, ACDir: ac.Dir, DB: wr.DB, CurrentDB: wr.Current, NewestDB: wr.Newest, System: sys.Last, Event: wr.SystemEvent, Events: wr.Events, ImportantEvents: wr.ImportantEvents, EventCounts: wr.EventCounts, DBCopy: func(ctx context.Context, dst string) error { return wr.CopyTo(ctx, dst, time.Now()) }, MetricsCopy: wr.CopyMetricsTo,
		AlarmList: func(pg store.AlarmPaging) ([]alarm.Entry, int, error) { return listAlarms(wr, pg, ac.Peek) }, Version: version, Started: time.Now(),
		InZone:       func() int { return int(inZone.Load()) },
		ReceiverHost: recvStats.HostInfo,
		ConvertError: wr.ConvertError, Work: wr.Work, Jobs: wr.Jobs,
		Unusable: func() (names []string) {
			main, metrics := wr.Unusable()
			for _, f := range []struct {
				name string
				err  error
			}{{filepath.Base(cs.DBPath()), main}, {filepath.Base(store.MetricsPath(cs.DBPath())), metrics}, {acdb.FileName, ac.Unusable()}, {reflist.FileName, refs.Unusable()}} {
				if f.err != nil {
					names = append(names, f.name)
				}
			}
			return names
		},
		Query: &query.Q{Src: wr, Passes: wr, Unfinished: unfinished.Load}, Marks: wr,
		DBStatus: func() web.DBStatusDTO {
			st := wr.Status()
			return web.DBStatusDTO{OK: st.OK, Full: st.Full, Error: st.Error, Buffered: st.Buffered, Dropped: st.Dropped, Path: st.Path, NextFlushMS: nextMS(st.NextFlush), Writing: st.Writing, Writes: st.Writes}
		}}
	// The requests end with the service: the live stream at once, a backup being made, too.
	srv := &http.Server{Handler: pages.Handler(), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 2 * time.Minute, BaseContext: func(net.Listener) context.Context { return ctx }}
	if source != nil {
		safe.Go("receiver source", func() { source.Run(ctx) })
	}
	safe.Go("receiver jobs", func() { own.Run(ctx) })
	safe.Go("update result", func() {
		t := time.NewTicker(5 * time.Second)
		defer t.Stop()
		for {
			reportUpdate(updateDir, bstate, wr.SystemEvent)
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	})
	safe.Go("poller", func() { p.Run(ctx) })
	safe.Go("receiver statistics", func() { recvStats.Run(ctx) })
	eng := alarm.NewEngine(cs)
	eng.BaseURL = func() string {
		host := alarm.LocalIPv4()
		if host == "" {
			host, _ = os.Hostname()
		}
		if host == "" {
			return ""
		}
		return fmt.Sprintf("http://%s:%d", host, *port)
	}
	eng.ReceiverURL = func() string {
		if source != nil {
			return source.URL()
		}
		return cs.Get().Receiver.URL
	}
	eng.Lookup = func(hex string) (string, string, string, string) {
		in := ac.Get(hex)
		return in.Registration, in.TypeCode, in.Operator, in.MissionFlags()
	}
	eng.Event, eng.Backup, eng.Version = wr.SystemEvent, bstate, version
	eng.OutageOpen = func() (bool, error) { return alarm.OutageOpen(wr, time.Now()) }
	gate := &alarmGate{add: wr.AddAlarm}
	eng.Log = func(e alarm.Entry) {
		proto.Add(e)
		gate.Add(store.AlarmRec{Rule: e.Rule, Aircraft: e.Aircraft, Hex: e.Hex, TS: e.Time, Trigger: e.Trigger,
			Recipients: e.Recipients, Status: e.Status, Attempt: e.Attempt, Error: e.Error,
			Callsign: e.Callsign, Registration: e.Registration, Einsatz: e.Einsatz, EinsatzGrund: e.EinsatzGrund})
		log.Printf("Alarm [%s] %s (%s): %s %s", e.Rule, e.Aircraft, strings.Join(e.Recipients, ","), e.Status, i18n.Unpack(i18n.Default, e.Error))
	}
	tickDone := make(chan struct{})
	go func() {
		defer close(tickDone)
		t := time.NewTicker(time.Second)
		defer t.Stop()
		var sampled time.Time
		var openWritten time.Time // when the open periods of the counter were last queued
		undervoltage := false     // as last read
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				// Not the time of the tick: it is old after waiting for the database (VACUUM),
				// and the rates of the computer would be taken over too short a time.
				now := time.Now()
				safe.Do("tick", func() {
					tr.See(now)
					st := p.Status()
					if !st.Online {
						tr.Expire(now)
					}
					all := tr.All()
					// half a second of slack for the jitter of the ticker
					if d := now.Sub(sampled); d >= metrics.SampleEvery-500*time.Millisecond || d < 0 {
						sampled = now
						snap := sys.Read(now)
						undervoltage = snap != nil && snap.Power != nil && snap.Power.Now
						fc.FeedSystem(systemValues(snap), now)
					}
					// Ended periods every second, the open ones once a minute: what a power
					// failure costs is the same as with the old figures.
					wr.AddBlocks(fc.Closed(now))
					unfinished.Store(fc.Unfinished())
					if d := now.Sub(openWritten); d >= time.Minute || d < 0 {
						openWritten = now
						wr.AddBlocks(fc.Open())
					}
					gate.Hold()
					defer gate.Release() // after the overflights below
					alerted := eng.Tick(all, now)
					for _, a := range all { // fills aircraft.db from aircraft.json or in the background
						if in, ok := acdb.InfoFromAircraft(a.Aircraft); ok {
							ac.Offer(a.Hex, in)
						} else {
							ac.Get(a.Hex)
						}
					}
					if zp, ok := zone.ParamsFrom(cs.Get()); ok {
						zp.Aircraft = func(t *tracker.Track) selection.Aircraft { return ac.Peek(t.Hex).Aircraft(t) }
						wr.Add(machine.Tick(all, now, zp, alerted...))
						inZone.Store(int32(machine.InZone()))
					} else {
						wr.Add(machine.CloseAll(now)) // the house was removed: nothing would end them
						inZone.Store(0)
					}
					dbs := wr.Status()
					eng.DBTick(dbs.Failing, dbs.Since, dbs.Error, now)
					eng.SystemTick(st.Online, st.OfflineSince, st.LastError, now)
					eng.EventTick(st.Online, st.OfflineSince, undervoltage, now)
				})
			}
		}
	}()
	checked := func() []alarm.CheckedFile { // monthly, for damage
		return []alarm.CheckedFile{{Kind: backup.KindOverflights, Path: cs.DBPath()}, {Kind: backup.KindMetrics, Path: store.MetricsPath(cs.DBPath())}}
	}
	spaceDone := everyMinute(ctx, "free space", func(now time.Time) {
		// What a backup or compacting takes is free again soon and no reason to warn or to delete.
		passing := func() bool { return pages.CopiesOnCard() || store.Compacting() }
		if passing() {
			return
		}
		if d := store.Disk(cs.DBPath()); !passing() {
			eng.SpaceTick(d, wr.Used, bstate, now)
		}
	})
	damageDone := everyMinute(ctx, "damage", func(now time.Time) { eng.DamageTick(checked(), bstate, now) })
	weekDone := everyMinute(ctx, "weekly summary", func(now time.Time) {
		// An unreachable database is reported elsewhere; the next minute tries again.
		if err := eng.WeekTick(wr, &query.Q{Src: wr, Passes: wr}, now); err != nil && err != store.ErrNoDB {
			log.Printf("weekly summary: %v", err)
		}
	})
	healthDone := everyMinute(ctx, "reception check", func(now time.Time) {
		if err := eng.ReceptionTick(&query.Q{Src: wr, Passes: wr}, wr, bstate, now); err != nil && err != store.ErrNoDB {
			log.Printf("reception check: %v", err)
		}
	})
	updateDone := everyMinute(ctx, "new version", func(now time.Time) { updates.Tick(ctx, now) })
	up := &upkeep{started: time.Now(), wr: wr, cs: cs, state: bstate, eng: eng, files: checked, changed: pages.OverflightsChanged}
	maintDone := everyMinute(ctx, "maintenance", func(now time.Time) { up.tick(ctx, now) })
	flushDone := make(chan struct{})
	go func() {
		defer close(flushDone)
		t := time.NewTicker(store.TickInterval())
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				safe.Do("flush", func() {
					now := time.Now()
					if err := wr.Tick(now); err != nil {
						log.Printf("database: %v", err)
					}
					if err := ac.Tick(now); sqlitedrv.Full(err) {
						log.Printf("aircraft database: %v", err)
					}
					acEvent(ac.Unusable())
					listEvent(refs.Unusable())
					logx.Debugf("write tick: %d positions buffered", wr.Status().Buffered)
				})
			}
		}
	}()
	safe.Go("web", func() {
		if err := srv.Serve(ln); err != http.ErrServerClosed {
			log.Printf("web server: %v", err)
		}
	})
	log.Printf("ADSBWatch running: http://localhost:%d (settings: %s)", *port, filepath.Join(dir, config.FileName))
	<-ctx.Done()
	wr.Ending()
	sctx, c := context.WithTimeout(context.Background(), 3*time.Second)
	defer c()
	if srv.Shutdown(sctx) != nil {
		srv.Close() // cuts what is still running, e.g. a hanging upload that refs.Close would wait for
	}
	// Clean shutdown (SPEC 11): end open passes and write the buffer.
	<-flushDone
	<-spaceDone
	<-damageDone
	<-weekDone
	<-healthDone
	<-updateDone
	<-maintDone
	<-tickDone   // the zone machine is single-goroutine: wait before touching it
	refs.Close() // stops a running import; before the databases it works on are closed
	now := time.Now()
	wr.Add(machine.CloseAll(now))
	wr.AddBlocks(fc.Closed(now))
	wr.AddBlocks(fc.End())
	eng.Close() // the results of the last mails belong into the log
	if e := ac.Close(now); e != nil {
		log.Printf("aircraft database on shutdown: %v", e)
	}
	if e := wr.Close(now); e != nil {
		log.Printf("database on shutdown: %v (%d positions were lost)", e, wr.Status().Buffered)
	}
	if restarting.Load() && sigs.Err() == nil {
		return errRestart
	}
	return nil
}

// unusableEvent returns a function that records as system events when the database name cannot be used (err) and when
// it can again. The writer does that itself for its two.
func unusableEvent(name string, event func(time.Time, string, string)) func(err error) {
	bad := false
	return func(err error) {
		switch {
		case err != nil && !bad:
			event(time.Now(), "error", i18n.PackKey("event.db_unusable", "name", name, "error", err))
		case err == nil && bad:
			event(time.Now(), "info", i18n.PackKey("event.db_usable", "name", name))
		}
		bad = err != nil
	}
}

// reportRestore records what the exchange of files at this start has done.
func reportRestore(wr *store.Writer, st *backup.StateFile, r *backup.Result) {
	now := time.Now()
	var replaced []backup.Kind
	defer func() {
		// Written before the result is forgotten; if that fails, it is written later like every event.
		if err := wr.OpenFiles(now); err != nil {
			log.Printf("database: %v", err)
		}
		if err := st.Reported(replaced...); err != nil {
			log.Printf("backup state: %v", err)
		}
	}()
	if r.Err != nil {
		log.Printf("restore of %v failed, the previous files are back: %v", r.Kinds, i18n.Msg(i18n.Default, r.Err))
		wr.SystemEvent(now, "error", i18n.PackKey("event.restore_failed", "error", r.Err))
		return
	}
	log.Printf("replaced: %v, cleared: %v", r.Kinds, r.Cleared)
	if r.Has(backup.KindOverflights) {
		wr.SystemEvent(now, "info", i18n.PackKey("event.db_replaced"))
	}
	if r.Cleared && r.Has(backup.KindMetrics) {
		wr.SystemEvent(now, "info", i18n.PackKey("event.metricsdb_cleared"))
	}
	if r.LimitOff {
		wr.SystemEvent(now, "warn", i18n.PackKey("event.limit_off", "gb", r.LimitGB))
	}
	replaced = r.Kinds
}

// reportUpdate records the result of an update as a system event, once.
func reportUpdate(dir string, st *backup.StateFile, event func(time.Time, string, string)) {
	p, ok := update.ReadProgress(dir)
	if !ok || p.Running() || p.StartedMS == st.Load().UpdateReported {
		return
	}
	if err := st.Update(func(s *backup.State) { s.UpdateReported = p.StartedMS }); err != nil {
		log.Printf("update: %v", err) // the next look would repeat it
		return
	}
	switch p.Outcome(version) {
	case update.ResultDone:
		event(time.Now(), "info", i18n.PackKey("event.update_done", "version", p.Version))
	case update.ResultCancelled:
	default:
		if p.Version == "" { // "adsbwatchd update" in the terminal did not get to know it
			event(time.Now(), "warn", i18n.PackKey("event.update_failed_early", "error", p.Error))
			return
		}
		event(time.Now(), "warn", i18n.PackKey("event.update_failed", "version", p.Version, "error", p.Error))
	}
}

// systemValues picks the values of this computer that are kept over time.
func systemValues(s *sysinfo.Snapshot) map[metrics.Key]float64 {
	if s == nil {
		return nil
	}
	out := map[metrics.Key]float64{}
	for k, v := range map[metrics.Key]*float64{
		metrics.SysCPU: s.CPU, metrics.SysTemp: s.Temp, metrics.SysMem: s.MemPct, metrics.SysSwap: s.Swap,
		metrics.NetRx: s.NetRx, metrics.NetTx: s.NetTx, metrics.DiskRead: s.DiskRead, metrics.DiskWrite: s.DiskWrite,
	} {
		if v != nil {
			out[k] = *v
		}
	}
	for i, v := range s.Cores {
		if i < metrics.Cores {
			out[metrics.SysCPU0+metrics.Key(i)] = v
		}
	}
	if s.WLAN != nil {
		out[metrics.WLAN] = *s.WLAN
	}
	return out
}

// applyReference brings the aircraft database in line with the list after it was loaded
// or removed, and returns the number of changed aircraft.
func applyReference(ctx context.Context, ac *acdb.Lookup, refs *reflist.Manager, loaded bool) int {
	if loaded {
		ac.SetReference(refs.Lookup)
	} else {
		ac.SetReference(nil)
	}
	return ac.ReapplyReference(ctx)
}

// finishList brings the known aircraft in line with the list in the background if that was interrupted, or if one of
// the two files was replaced without the other.
func finishList(ac *acdb.Lookup, refs *reflist.Manager) {
	if id, ok := ac.Applied(); !ok || id == refs.State().ID() {
		return
	}
	if c, err := refs.Claim(); err == nil {
		c.Finish(true)
	}
}

// listAlarms reads a page of the alarm log from the database as protocol entries, and the number of all.
func listAlarms(wr *store.Writer, pg store.AlarmPaging, peek func(hex string) acdb.Info) ([]alarm.Entry, int, error) {
	recs, total, err := wr.ListAlarms(pg)
	if err != nil {
		return nil, 0, err
	}
	out := make([]alarm.Entry, len(recs))
	for i, r := range recs {
		out[i] = alarm.Entry{Time: r.TS, Trigger: r.Trigger, PassID: r.PassID, Rule: r.Rule, Aircraft: r.Aircraft, Hex: r.Hex,
			Recipients: r.Recipients, Status: r.Status, Attempt: r.Attempt, Error: r.Error,
			Callsign: r.Callsign, Registration: r.Registration, Einsatz: r.Einsatz, EinsatzGrund: r.EinsatzGrund,
			MinHeightM: r.MinHeightM, MinDistM: r.MinDistM}
		completeAlarm(&out[i], peek)
	}
	return out, total, nil
}

// completeAlarm fills, for display only, what neither the alarm nor its zone pass has: the
// registration from the aircraft database, the callsign from the aircraft column of older
// entries (which holds the hex code if there was no callsign).
func completeAlarm(e *alarm.Entry, peek func(hex string) acdb.Info) {
	if e.Registration == "" && e.Hex != "" {
		e.Registration = peek(e.Hex).Registration
	}
	if e.Callsign == "" && e.Aircraft != "-" && !strings.EqualFold(e.Aircraft, e.Hex) {
		e.Callsign = e.Aircraft
	}
}

// nextMS converts a time to UTC milliseconds (0 for the zero time).
func nextMS(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

// storedBlock returns the stored block of one period (nil = none); an error while metrics.db is
// not reachable (the counter merges the period when it is back).
func storedBlock(w *store.Writer, ts, span int64) (*figures.Block, error) {
	bs, ok, err := w.ReadBlocks(ts, ts+1, span)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errors.New("metrics.db not reachable")
	}
	for _, b := range bs {
		if b.TS == ts && b.Span == span {
			return b, nil
		}
	}
	return nil, nil
}
