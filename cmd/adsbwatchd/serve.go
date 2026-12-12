package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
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
	"adsbwatch/internal/daily"
	"adsbwatch/internal/i18n"
	"adsbwatch/internal/logx"
	"adsbwatch/internal/metrics"
	"adsbwatch/internal/poller"
	"adsbwatch/internal/record"
	"adsbwatch/internal/reflist"
	"adsbwatch/internal/safe"
	"adsbwatch/internal/store"
	"adsbwatch/internal/swap"
	"adsbwatch/internal/sysinfo"
	"adsbwatch/internal/tracker"
	"adsbwatch/internal/web"
	"adsbwatch/internal/zone"
)

// cmdServe runs poller, tracker and the web server.
func cmdServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	url := fs.String("url", defaultURL, "URL of aircraft.json (overrides the setting)")
	cfgDir := fs.String("config-dir", "", "folder containing config.json (default: the user's settings folder)")
	replay := fs.String("replay", "", "replay a recording (.ndjson) instead of polling the receiver")
	port := fs.Int("port", 8090, "web port (overrides the setting)")
	logDir := fs.String("log-dir", "", "folder for log files (default: the user's log folder)")
	logLevel := fs.String("log-level", "info", "log level: info or debug")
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
	cs, err := config.Open(dir)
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
	// Figures per calendar day (internal/daily). The time zone is kept: reading it again for
	// every value would load the zone data each time.
	var tzLoc atomic.Pointer[time.Location]
	tzLoc.Store(cs.Get().Location())
	cs.Subscribe(func(old, n config.Config) { tzLoc.Store(n.Location()) })
	dc := daily.New(func() *time.Location { return tzLoc.Load() })
	var dailyAt func() daily.Location // set when the receiver values exist
	h := func(s *adsb.Snapshot, recv time.Time) {
		tr.Update(s, recv)
		if dailyAt != nil {
			dc.Poll(s, recv, dailyAt())
		}
	}
	var p *poller.Poller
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
		p = poller.NewHTTP(*url, h)
		p.SetInterval(time.Duration(cfg.Receiver.IntervalSec * float64(time.Second)))
		cs.Subscribe(func(old, n config.Config) {
			if n.Receiver.URL != old.Receiver.URL {
				p.SetURL(n.Receiver.URL)
			}
			if n.Receiver.IntervalSec != old.Receiver.IntervalSec {
				p.SetInterval(time.Duration(n.Receiver.IntervalSec * float64(time.Second)))
			}
		})
	}

	// In-memory copy of the newest alarms, used while the database is unreachable. The durable
	// log is the `alarms` table; the old alarmlog.ndjson is imported once by the writer.
	proto, _ := alarm.OpenProtocol("", 1000)
	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", *port))
	if err != nil {
		return fmt.Errorf("port %d not available: %w", *port, err)
	}
	// What an interrupted restore or clear left behind goes before the databases are opened.
	if err := backup.Clean(cs.DBPath()); err != nil {
		log.Printf("database: %v", err)
	}
	// Aircraft database (aircraft.db next to adsbwatch.db): type/country per hex, looked up at the receiver.
	ac := acdb.New(func() string { return filepath.Join(filepath.Dir(cs.DBPath()), acdb.FileName) },
		func() string { return acdb.BaseFromReceiverURL(cs.Get().Receiver.URL) }, store.FlushEvery)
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
		Changed: func(loaded bool) {
			n := applyReference(ac, refs, loaded)
			if err := ac.Flush(time.Now()); err != nil {
				log.Printf("aircraft database: %v", err)
			}
			wr.Reclassify()
			log.Printf("aircraft list: %d aircraft changed", n)
		},
	})
	if err := refs.OpenExisting(); err != nil {
		log.Printf("aircraft list: %v", i18n.Unpack(i18n.Default, i18n.Pack(err)))
	}
	if refs.State().Loaded {
		ac.SetReference(refs.Lookup)
	}
	// Database writer (SPEC 8): a missing database never stops the service. It opens the
	// database only after the aircraft database is loaded: opening starts the mission
	// re-evaluation of old passes, which needs Peek.
	wr = store.NewWriter(cs.DBPath)
	wr.Logf = log.Printf
	wr.Daily = dc
	wr.Legacy = filepath.Join(dir, "alarmlog.ndjson")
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
	if err := wr.Flush(time.Now()); err != nil {
		log.Printf("database: %v (the service keeps running and buffers)", err)
	}
	if err := wr.RestoreDaily(time.Now()); err != nil {
		log.Printf("daily figures: %v", err)
	}
	if pwReset {
		log.Printf("settings password removed (%s)", config.ResetPasswordFile)
		wr.SystemEvent(time.Now(), "info", i18n.PackKey("event.settings_password_reset"))
	}
	if len(problems) > 0 { // the count only: the messages may name mail addresses
		wr.SystemEvent(time.Now(), "warn", i18n.PackKey("event.settings_invalid", "n", len(problems)))
	}
	// Automatic backup (SPEC 8), only with a backup folder (set by the installer on the Pi).
	bstate := &backup.StateFile{Path: filepath.Join(dir, backup.StateName)}
	if err := bstate.Started(time.Now()); err != nil {
		log.Printf("backup: %v", err)
	}
	var auto *backup.Auto
	bdir := os.Getenv("ADSBWATCH_BACKUP_DIR")
	if bdir != "" {
		auto = &backup.Auto{Dir: bdir, State: bstate, Free: store.FreeBytes, Total: store.TotalBytes, Logf: log.Printf,
			Event: wr.SystemEvent,
			Build: func(w io.Writer, now time.Time) error {
				b, err := backup.Prepare(backup.Source{Dir: ac.Dir(),
					Overflights: func(dst string) error { return wr.CopyTo(dst, time.Now()) },
					Metrics:     func(dst string) error { return wr.CopyMetricsTo(dst, time.Now()) },
					Aircraft:    func(dst string) error { return ac.CopyTo(dst, time.Now()) },
					List:        refs.CopyTo, Settings: cs.Export})
				if err != nil {
					return err
				}
				defer b.Close()
				return b.Write(w, now)
			}}
	}
	// Values for the reception page: stats.json and receiver.json next to aircraft.json,
	// status.json at the root of the same server.
	recvStats := metrics.NewReceiver(func() string { return p.Status().URL })
	dailyAt = func() daily.Location { // the antenna as in sample(): receiver.json, else the house
		var l daily.Location
		l.Lat, l.Lon, l.OK = recvStats.Location()
		if h := cs.Get().House; !l.OK && h.Lat != nil && h.Lon != nil {
			l.Lat, l.Lon, l.OK = *h.Lat, *h.Lon, true
		}
		return l
	}
	sys := sysinfo.NewSystem() // load, temperature, ... of this computer (Linux only)
	machine := zone.New()
	var inZone atomic.Int32 // aircraft in the zone, written by the tick loop, read by /api/status
	srv := &http.Server{
		Handler: (&web.Server{Tracker: tr, Poller: p, Config: cs, BackupState: bstate, BackupDir: bdir, Alarms: proto, Lookup: ac.Get, RefList: refs, RefCopy: refs.CopyTo, Free: store.FreeBytes,
			ClearDB: func() error {
				old, err := wr.Replace(time.Now(), "")
				if err == nil && old != "" {
					err = swap.Remove(old)
				}
				return err
			},
			ClearMetrics: func() error { return wr.ClearMetrics(time.Now()) },
			ClearAircraft: func() error {
				old, err := ac.Replace(time.Now(), "")
				if err == nil && old != "" {
					err = swap.Remove(old)
				}
				return err
			},
			Restore: func(zipPath string, list func(string) error) error {
				// Not the context of the request: a restore that has begun is finished.
				return backup.Restore(context.Background(), zipPath, ac.Dir(), backup.Targets{
					Overflights: func(src string) (string, error) { return wr.Replace(time.Now(), src) },
					Metrics:     func(src string) (string, error) { return wr.ReplaceMetrics(time.Now(), src) },
					Aircraft:    func(src string) (string, error) { return ac.Replace(time.Now(), src) },
					List:        list, Settings: cs.PrepareImport, Free: store.FreeBytes, Logf: log.Printf,
				})
			},
			ACStats: ac.Stats, ACCopy: func(dst string) error { return ac.CopyTo(dst, time.Now()) }, ACDir: ac.Dir, DB: wr.DB, Metrics: wr, Days: wr, Window: wr, System: sys.Last, Events: wr.Events, ImportantEvents: wr.ImportantEvents, EventCounts: wr.EventCounts, DBCopy: func(dst string) error { return wr.CopyTo(dst, time.Now()) }, MetricsCopy: func(dst string) error { return wr.CopyMetricsTo(dst, time.Now()) },
			AlarmList: func() ([]alarm.Entry, error) { return listAlarms(wr, ac.Peek) }, Version: version, Started: time.Now(),
			InZone: func() int { return int(inZone.Load()) },
			ReceiverHost: recvStats.HostInfo,
			DBStatus: func() web.DBStatusDTO {
				st := wr.Status()
				return web.DBStatusDTO{OK: st.OK, Error: st.Error, Buffered: st.Buffered, Dropped: st.Dropped, Path: st.Path, NextFlushMS: nextMS(st.NextFlush)}
			}}).Handler(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	safe.Go("poller", func() { p.Run(ctx) })
	safe.Go("receiver statistics", func() { recvStats.Run(ctx) })
	collector := metrics.NewCollector()
	eng := alarm.NewEngine(cs)
	defer eng.Close()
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
	eng.Lookup = func(hex string) (string, string, string, string) {
		in := ac.Get(hex)
		return in.Registration, in.TypeCode, in.Operator, in.MissionFlags()
	}
	eng.Event = wr.SystemEvent
	eng.OutageOpen = func() (bool, error) { return alarm.OutageOpen(wr, time.Now()) }
	eng.Log = func(e alarm.Entry) {
		proto.Add(e)
		wr.AddAlarm(store.AlarmRec{Rule: e.Rule, Aircraft: e.Aircraft, Hex: e.Hex, TS: e.Time, Trigger: e.Trigger,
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
		undervoltage := false // as last read
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				// Not the time of the tick: it is old after waiting for the database (VACUUM),
				// and the rates of the computer would be taken over too short a time.
				now := time.Now()
				safe.Do("tick", func() {
					all := tr.All()
					// half a second of slack for the jitter of the ticker
					if d := now.Sub(sampled); d >= metrics.SampleEvery-500*time.Millisecond || d < 0 {
						sampled = now
						sm := sample(now, all, p.Status(), recvStats)
						temp, load := recvStats.Host(now)
						snap := sys.Read(now)
						undervoltage = snap != nil && snap.Power != nil && snap.Power.Now
						sm.System = addHostValues(systemValues(snap), temp, load)
						rec := collector.Add(sm)
						dc.Apply(rec) // before the write: positions and ranges of the counter
						wr.AddMetrics(rec)
						dc.Minute(rec)
					}
					eng.Tick(all, now)
					for _, a := range all { // fills aircraft.db from aircraft.json or in the background
						if in, ok := acdb.InfoFromAircraft(a.Aircraft); ok {
							ac.Offer(a.Hex, in)
						} else {
							ac.Get(a.Hex)
						}
					}
					if zp, ok := zone.ParamsFrom(cs.Get()); ok {
						wr.Add(machine.Tick(all, now, zp))
						inZone.Store(int32(machine.InZone()))
					} else {
						inZone.Store(0)
					}
					dbs := wr.Status()
					eng.DBTick(dbs.Failing, dbs.Since, dbs.Error, now)
					st := p.Status()
					eng.SystemTick(st.Online, st.OfflineSince, st.LastError, now)
					eng.EventTick(st.Online, st.OfflineSince, undervoltage, now)
				})
			}
		}
	}()
	// Nightly maintenance at 03:30 (SPEC 8): retention, optimize, checkpoint, monthly VACUUM.
	maintDone := make(chan struct{})
	go func() {
		defer close(maintDone)
		last := store.MaintInitial(time.Now(), cs.Get().Location())
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-t.C:
				safe.Do("weekly summary", func() {
					// An unreachable database is reported elsewhere; the next minute tries again.
					if err := eng.WeekTick(wr, now); err != nil && err != store.ErrNoDB {
						log.Printf("weekly summary: %v", err)
					}
				})
				safe.Do("maintenance", func() {
					loc := cs.Get().Location() // read each time: the setting applies at once
					if !store.MaintDue(now, last, loc) {
						return
					}
					res, err := wr.Maintain(now, cs.Get().Database.RetentionMonths)
					if err == store.ErrNoDB {
						return // database unreachable: try again next minute
					}
					last = now
					if err != nil {
						log.Printf("maintenance failed: %v", err)
					} else {
						log.Printf("maintenance: %d positions deleted, vacuumed: %v", res.DeletedPositions, res.Vacuumed)
					}
					auto.Run(ctx, time.Now().In(loc))
				})
			}
		}
	}()
	flushDone := make(chan struct{})
	go func() {
		defer close(flushDone)
		t := time.NewTicker(store.TickInterval())
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-t.C:
				safe.Do("flush", func() {
					if err := wr.Tick(now); err != nil {
						log.Printf("database: %v", err)
					}
					if err := ac.Tick(now); err != nil {
						log.Printf("aircraft database: %v", err)
					}
					logx.Debugf("Schreibtakt: %d Positionen gepuffert", wr.Status().Buffered)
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
	sctx, c := context.WithTimeout(context.Background(), 3*time.Second)
	defer c()
	err = srv.Shutdown(sctx)
	if err != nil {
		srv.Close() // cuts what is still running, e.g. a hanging upload that refs.Close would wait for
	}
	// Clean shutdown (SPEC 11): end open passes and write the buffer.
	<-flushDone
	<-maintDone
	<-tickDone   // the zone machine is single-goroutine: wait before touching it
	refs.Close() // stops a running import; before the databases it works on are closed
	now := time.Now()
	wr.Add(machine.CloseAll(now))
	rec := collector.Flush() // the minute begun
	dc.Apply(rec)
	wr.AddMetrics(rec)
	dc.Minute(rec)
	if e := ac.Close(now); e != nil {
		log.Printf("aircraft database on shutdown: %v", e)
	}
	if e := wr.Close(now); e != nil {
		log.Printf("database on shutdown: %v (%d positions were lost)", e, wr.Status().Buffered)
	}
	return err
}

// sample puts together what the reception values are made of.
func sample(now time.Time, all []tracker.Track, st poller.Status, rs *metrics.Receiver) metrics.Sample {
	s := metrics.Sample{Now: now, Online: st.Online, MsgPerSec: st.MsgPerSec, Aircraft: all, Stats: rs.TakeStats()}
	if !st.RateKnown {
		s.MsgPerSec = math.NaN() // no value, not 0
	}
	return s
}

// addHostValues adds the values of the receiver's device (status.json) to those of
// this computer, so they are kept while the receiver counts as offline too. out may
// be nil; nil values are left out.
func addHostValues(out map[metrics.Key]float64, temp, load *float64) map[metrics.Key]float64 {
	for k, v := range map[metrics.Key]*float64{metrics.RcvTemp: temp, metrics.RcvCPU: load} {
		if v == nil {
			continue
		}
		if out == nil { // no values of this computer (not Linux)
			out = map[metrics.Key]float64{}
		}
		out[k] = *v
	}
	return out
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
func applyReference(ac *acdb.Lookup, refs *reflist.Manager, loaded bool) int {
	if loaded {
		ac.SetReference(refs.Lookup)
	} else {
		ac.SetReference(nil)
	}
	return ac.ReapplyReference()
}

// maxAlarmList caps the alarm log sent to the web page. The page loads the whole list
// and sorts and pages it in the browser; the cap bounds memory and transfer time on a
// Pi Zero (about 300 bytes per entry). Keep in sync with MAX_ALARMS in alarms.html.
const maxAlarmList = 20000

// listAlarms reads the newest maxAlarmList alarm log entries from the database as protocol entries.
func listAlarms(wr *store.Writer, peek func(hex string) acdb.Info) ([]alarm.Entry, error) {
	recs, err := wr.ListAlarms(maxAlarmList)
	if err != nil {
		return nil, err
	}
	out := make([]alarm.Entry, len(recs))
	for i, r := range recs {
		out[i] = alarm.Entry{Time: r.TS, Trigger: r.Trigger, PassID: r.PassID, Rule: r.Rule, Aircraft: r.Aircraft, Hex: r.Hex,
			Recipients: r.Recipients, Status: r.Status, Attempt: r.Attempt, Error: r.Error,
			Callsign: r.Callsign, Registration: r.Registration, Einsatz: r.Einsatz, EinsatzGrund: r.EinsatzGrund,
			MinHeightM: r.MinHeightM, MinDistM: r.MinDistM}
		completeAlarm(&out[i], peek)
	}
	return out, nil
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
