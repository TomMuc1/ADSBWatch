// Package web serves the REST API and the embedded browser UI (SPEC section 9).
package web

import (
	"adsbwatch/internal/acdb"
	"adsbwatch/internal/adsb"
	"adsbwatch/internal/alarm"
	"adsbwatch/internal/backup"
	"adsbwatch/internal/config"
	"adsbwatch/internal/einsatz"
	"adsbwatch/internal/geo"
	"adsbwatch/internal/mailer"
	"adsbwatch/internal/reflist"
	"adsbwatch/internal/store"
	"adsbwatch/internal/sysinfo"
	"embed"
	"encoding/json"
	"io/fs"
	"math"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"adsbwatch/internal/poller"
	"adsbwatch/internal/tracker"
)

//go:embed static
var staticFS embed.FS

// Server bundles the dependencies of the HTTP handlers.
type Server struct {
	Tracker *tracker.Tracker
	Poller  *poller.Poller
	Config  *config.Store // optional; enables /api/config
	Version string
	Started time.Time
	Now     func() time.Time // injectable for tests
	Alarms  *alarm.Protocol  // optional; enables /api/alarms (in-memory fallback)
	// AlarmList reads the alarm log from the database, newest first; an error means the
	// database is unreachable and the in-memory log is served instead. Optional.
	AlarmList func() ([]alarm.Entry, error)
	// MailSender sends mails; nil means mailer.Send (injectable for tests).
	MailSender func(s mailer.Settings, to []string, m mailer.Message) error
	// DB returns the open database for /api/passes; nil = history not available.
	DB func() (*store.DB, error)
	// Metrics serves /api/metrics; nil = not available.
	Metrics MetricsSource
	// Days serves /api/reception/days; nil = not available.
	Days DaysSource
	// Window serves /api/reception/window; nil = not available.
	Window WindowSource
	// DBCopy copies the running database to a new file (backup); nil = not available.
	DBCopy func(dst string) error
	// MetricsCopy copies the running metrics.db to a new file (backup); nil = left out.
	MetricsCopy func(dst string) error
	// BackupState remembers the last download of a backup; nil = no reminder. BackupDir is
	// the folder of the automatic backups, "" = switched off.
	BackupState *backup.StateFile
	BackupDir   string
	// RefCopy copies the loaded aircraft list to a new file (reflist.ErrNotLoaded = there is
	// none). With DBCopy, ACCopy and ACDir it makes up /api/backup; nil = left out.
	RefCopy func(dst string) error
	// Restore puts the checked files of an upload in place; list replaces the aircraft
	// list. ClearDB, ClearMetrics and ClearAircraft empty one
	// database. All four are nil without databases.
	// Free reports the free bytes in a folder (checked before a restore); nil = not checked.
	Free          func(dir string) (uint64, error)
	Restore       func(files *backup.Prepared, list func(src string) error) error
	ClearDB       func() error
	ClearMetrics  func() error
	ClearAircraft func() error
	// Events returns the newest system events (database + pending), newest first. Optional.
	Events func(n int) ([]store.Event, error)
	// ImportantEvents is Events for warnings and errors only; EventCounts counts them since a
	// time. Both optional.
	ImportantEvents func(n int) ([]store.Event, error)
	EventCounts     func(since time.Time) (store.EventCounts, error)
	// DBStatus reports the database state; nil = no database attached.
	DBStatus func() DBStatusDTO
	// Lookup returns aircraft database info for a hex address (never blocks); nil = none.
	Lookup func(hex string) acdb.Info
	// ACStats serves /api/acdb; nil = no aircraft database.
	ACStats func() acdb.Stats
	// ACCopy copies the running aircraft database to a new file; ACDir is its folder, which is
	// the data folder. nil = not available.
	ACCopy func(dst string) error
	ACDir  func() string
	// RefList is the aircraft list (/api/reflist…); nil = not available.
	RefList *reflist.Manager
	// System returns the latest values of this computer for /api/system; nil = none.
	System func() *sysinfo.Snapshot
	// InZone reports the number of aircraft currently in the storage zone; nil = 0.
	InZone func() int
	// ReceiverHost returns status lights, versions and uptime of the receiver's
	// device (status.json), nil while there are none; nil = none.
	ReceiverHost func(now time.Time) *adsb.Host

	statsCache statsCache
	winCache   windowCache
	jobs       backupJobs // one backup download or restore at a time
	pending    pendingRestore

	mailTestMu   sync.Mutex
	mailTestLast time.Time

	// Wrong settings passwords in a row, and the pause they caused (auth.go).
	authMu    sync.Mutex
	authFails int
	authPause time.Time

	StreamInterval time.Duration // SSE push interval, default 1s
}

func (s *Server) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// Handler returns the full HTTP handler, restricted to private networks.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/health", s.health)
	mux.HandleFunc("/api/status", s.status)
	mux.HandleFunc("/api/aircraft", s.aircraft)
	mux.HandleFunc("/api/aircraft/", s.aircraftTrail)
	mux.HandleFunc("/api/stream", s.stream)
	mux.HandleFunc("/api/config", s.guard(s.configAPI))
	mux.HandleFunc("/api/config/problems", s.configProblems)
	mux.HandleFunc("/api/auth", s.authState)
	mux.HandleFunc("/api/auth/unlock", s.authUnlock)
	mux.HandleFunc("/api/auth/lock", s.authLock)
	mux.HandleFunc("/api/auth/password", s.authPassword)
	mux.HandleFunc("/api/i18n", s.i18nAPI)
	mux.HandleFunc("/api/mail/test", s.guard(s.mailTest))
	mux.HandleFunc("/api/acdb", s.acdbInfo)
	mux.HandleFunc("/api/reflist", s.reflistInfo)
	mux.HandleFunc("/api/reflist/load", s.guard(s.reflistLoad))
	mux.HandleFunc("/api/reflist/upload", s.guard(s.reflistUpload))
	mux.HandleFunc("/api/reflist/remove", s.guard(s.reflistRemove))
	mux.HandleFunc("/api/backup", s.backup)
	mux.HandleFunc("/api/backup/restore", s.guard(s.backupRestore))
	mux.HandleFunc("/api/backup/restore/apply", s.guard(s.restoreApply))
	mux.HandleFunc("/api/backup/restore/cancel", s.guard(s.restoreCancel))
	mux.HandleFunc("/api/backup/job", s.backupJob)
	mux.HandleFunc("/api/backup/reminder", s.backupReminder)
	mux.HandleFunc("/api/backup/reminder/dismiss", s.backupDismiss)
	mux.HandleFunc("/api/db", s.dbInfo)
	mux.HandleFunc("/api/db/clear", s.guard(s.dbClear))
	mux.HandleFunc("/api/metricsdb/clear", s.guard(s.metricsClear))
	mux.HandleFunc("/api/acdb/clear", s.guard(s.acdbClear))
	mux.HandleFunc("/api/alarms", s.alarms)
	mux.HandleFunc("/api/passes", s.passes)
	mux.HandleFunc("/api/stats", s.stats)
	mux.HandleFunc("/api/system", s.system)
	mux.HandleFunc("/api/metrics", s.metricsAPI)
	mux.HandleFunc("/api/metrics/directions", s.directionsAPI)
	mux.HandleFunc("/api/reception/days", s.receptionDays)
	mux.HandleFunc("/api/reception/window", s.receptionWindow)
	mux.HandleFunc("/api/passes/", s.passItem)
	sub, _ := fs.Sub(staticFS, "static")
	mux.Handle("/", http.FileServer(http.FS(sub)))
	return PrivateOnly(mux)
}

var privateNets = func() []*net.IPNet {
	var out []*net.IPNet
	for _, c := range []string{"127.0.0.0/8", "::1/128", "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "fe80::/10"} {
		_, n, _ := net.ParseCIDR(c)
		out = append(out, n)
	}
	return out
}()

// IsPrivate reports whether ip belongs to a loopback or private range.
func IsPrivate(ip net.IP) bool {
	if ip == nil {
		return false
	}
	for _, n := range privateNets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// PrivateOnly answers 403 for clients outside private address ranges.
func PrivateOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			host = r.RemoteAddr
		}
		// strip IPv6 zone (fe80::1%en0)
		if i := strings.IndexByte(host, '%'); i >= 0 {
			host = host[:i]
		}
		if !IsPrivate(net.ParseIP(host)) {
			http.Error(w, "access only from the private network", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(v)
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]string{"status": "ok"})
}

// StatusDTO is returned by /api/status.
type StatusDTO struct {
	Version      string  `json:"version"`
	Bits         int     `json:"bits"` // 32 or 64: which of the binaries is running
	UptimeS      int64   `json:"uptime_s"`
	Online       bool    `json:"online"`
	LastError    string  `json:"last_error,omitempty"`
	URL          string  `json:"url,omitempty"`
	Source       string  `json:"source,omitempty"` // detected decoder
	MsgPerSec    float64 `json:"msg_per_sec"`
	Aircraft     int     `json:"aircraft"`
	WithPosition int     `json:"with_position"`
	ClockSkewS   float64 `json:"clock_skew_s"`
	Polls        int64   `json:"polls"`
	Failures     int64   `json:"failures"`
	ServerTimeMs int64   `json:"server_time_ms"`
	InZone       int     `json:"in_zone"`   // aircraft currently in the storage zone
	HouseSet     bool    `json:"house_set"` // without a house there is no zone
	// DB is the database state; omitted when no database is attached.
	DB *DBStatusDTO `json:"db,omitempty"`
	// ReceiverHost describes the receiver's device from PiAware's status.json,
	// stats.json and Flightradar24's feeder; omitted while there are no valid values.
	ReceiverHost *ReceiverHostDTO `json:"receiver_host,omitempty"`
}

// ReceiverHostDTO holds status lights, versions, load and uptimes of the receiver's device.
type ReceiverHostDTO struct {
	Services        []adsb.Service `json:"services"`
	PiAwareVersion  string         `json:"piaware_version,omitempty"`
	Dump1090Version string         `json:"dump1090_version,omitempty"`
	UptimeS         *int64         `json:"uptime_s,omitempty"`
	CPUPercent      *float64       `json:"cpu_percent,omitempty"`
	TempC           *float64       `json:"temp_c,omitempty"`
	DecoderUptimeS  *int64         `json:"decoder_uptime_s,omitempty"`
	SamplesDropped  *float64       `json:"samples_dropped,omitempty"` // share, 0 to 1
}

// DBStatusDTO describes the database writer for the UI.
type DBStatusDTO struct {
	OK       bool   `json:"ok"`
	Error    string `json:"error,omitempty"`
	Buffered int    `json:"buffered"`
	Dropped  int64  `json:"dropped"`
	Path     string `json:"path"`
	// NextFlushMS is when the buffer is written next (UTC ms, 0 = unknown).
	NextFlushMS int64 `json:"next_flush_ms,omitempty"`
}

func (s *Server) statusDTO(r *http.Request, all []tracker.Track) StatusDTO {
	st := s.Poller.Status()
	withPos := 0
	for i := range all {
		if all[i].HasPos() {
			withPos++
		}
	}
	now := s.now()
	var db *DBStatusDTO
	if s.DBStatus != nil {
		d := s.DBStatus()
		d.Error = s.tr(r, d.Error)
		db = &d
	}
	inZone := 0
	if s.InZone != nil {
		inZone = s.InZone()
	}
	var host *ReceiverHostDTO
	if s.ReceiverHost != nil {
		if h := s.ReceiverHost(now); h != nil {
			host = &ReceiverHostDTO{Services: h.Services, PiAwareVersion: h.PiAwareVersion,
				Dump1090Version: h.Dump1090Version, CPUPercent: h.CPU, TempC: h.Temp, SamplesDropped: h.SamplesDropped}
			if host.Services == nil {
				host.Services = []adsb.Service{}
			}
			if h.Uptime != nil {
				u := int64(*h.Uptime)
				host.UptimeS = &u
			}
			if h.DecoderUptime != nil {
				u := int64(*h.DecoderUptime)
				host.DecoderUptimeS = &u
			}
		}
	}
	return StatusDTO{DB: db, InZone: inZone, HouseSet: s.home() != nil, ReceiverHost: host,
		Version: s.Version, Bits: strconv.IntSize, UptimeS: int64(now.Sub(s.Started).Seconds()),
		Online: st.Online, LastError: st.LastError, URL: st.URL, Source: st.Source,
		MsgPerSec: st.MsgPerSec, Aircraft: len(all), WithPosition: withPos,
		ClockSkewS: st.ClockSkew.Seconds(), Polls: st.Polls, Failures: st.Failures,
		ServerTimeMs: now.UnixMilli(),
	}
}

func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, s.statusDTO(r, s.Tracker.All()))
}

// AircraftDTO is one entry of /api/aircraft. Optional values are null.
type AircraftDTO struct {
	Hex       string   `json:"hex"`
	Flight    string   `json:"flight"`
	Ground    bool     `json:"ground"`
	AltBaroFt *float64 `json:"alt_baro_ft"`
	AltGeomFt *float64 `json:"alt_geom_ft"`
	FL        *int     `json:"fl"` // flight level from barometric altitude
	GSKt      *float64 `json:"gs_kt"`
	GSKmh     *float64 `json:"gs_kmh"`
	Track     *float64 `json:"track"`
	VRateMs   *float64 `json:"vrate_ms"`
	Squawk    string   `json:"squawk"`
	Emergency bool     `json:"emergency"`
	Category  string   `json:"category"`
	Lat       *float64 `json:"lat"`
	Lon       *float64 `json:"lon"`
	HasPos    bool     `json:"has_pos"`
	PosFresh  bool     `json:"pos_fresh"`
	Source    string   `json:"source"` // ADS-B, MLAT, TIS-B
	RSSI      *float64 `json:"rssi"`
	SeenS     float64  `json:"seen_s"`

	// Flight altitude in m as sent by the transponder (ground = 0); null when unknown.
	AltM *float64 `json:"alt_m"`

	// Relative to the house; null while the house is not configured (or data is missing).
	DistKm  *float64 `json:"dist_km"` // horizontal
	SlantKm *float64 `json:"slant_km"`
	Bearing *float64 `json:"bearing"` // degrees from the house to the aircraft

	// From the aircraft database (empty until looked up; registration/operator only if the source has them).
	Reg      string `json:"reg"`
	Operator string `json:"operator"`
	Type     string `json:"type"`
	TypeDesc string `json:"type_desc"`
	ICAODesc string `json:"icao_desc"` // e.g. L2J
	WTC      string `json:"wtc"`
	Country  string `json:"country"`

	// Mission classification (einsatz.Classify): "", "mil", "mil?", "gov", "gov?" and the reasons.
	Einsatz      string `json:"einsatz"`
	EinsatzGrund string `json:"einsatz_grund"`
}

// Home holds the values needed for house-relative data.
type Home struct {
	Lat, Lon float64
}

func (h *Home) apply(d *AircraftDTO, t *tracker.Track) {
	hm, ok := 0.0, d.AltM != nil
	if ok {
		hm = *d.AltM
	}
	if t.HasPos() {
		dist := geo.Haversine(h.Lat, h.Lon, *t.Lat, *t.Lon)
		d.DistKm = ptr(dist / 1000)
		d.Bearing = ptr(geo.Bearing(h.Lat, h.Lon, *t.Lat, *t.Lon))
		if ok {
			d.SlantKm = ptr(geo.SlantDistance(dist, hm) / 1000)
		}
	}
}

// home returns the configured house, or nil.
func (s *Server) home() *Home {
	if s.Config == nil {
		return nil
	}
	c := s.Config.Get()
	if !c.HouseSet() {
		return nil
	}
	return &Home{Lat: *c.House.Lat, Lon: *c.House.Lon}
}

func ptr(v float64) *float64 { return &v }

func toDTO(t *tracker.Track, now time.Time, home *Home) AircraftDTO {
	d := AircraftDTO{
		Hex: t.Hex, Flight: t.Flight, Ground: t.Ground, AltBaroFt: t.AltBaro, AltGeomFt: t.AltGeom,
		Track: t.Track, Squawk: t.Squawk, Category: t.Category, Lat: t.Lat, Lon: t.Lon,
		HasPos: t.HasPos(), PosFresh: t.PosFresh(now), RSSI: t.RSSI, Source: "ADS-B",
		SeenS: now.Sub(t.LastSeen).Seconds(),
	}
	if d.SeenS < 0 {
		d.SeenS = 0
	}
	if t.MLAT {
		d.Source = "MLAT"
	} else if t.TISB {
		d.Source = "TIS-B"
	}
	if m, _, ok := geo.FlightAltM(t.AltBaro, t.AltGeom, t.Ground); ok {
		d.AltM = ptr(m)
	}
	if t.AltBaro != nil && !t.Ground {
		fl := int(*t.AltBaro/100 + 0.5)
		if *t.AltBaro < 0 {
			fl = int(*t.AltBaro/100 - 0.5)
		}
		d.FL = &fl
	}
	if t.GS != nil {
		d.GSKt, d.GSKmh = t.GS, ptr(*t.GS*1.852)
	}
	rate := t.BaroRate
	if rate == nil {
		rate = t.GeomRate
	}
	if rate != nil {
		d.VRateMs = ptr(*rate * 0.3048 / 60)
	}
	d.Emergency = (t.Emergency != "" && t.Emergency != "none") ||
		t.Squawk == "7500" || t.Squawk == "7600" || t.Squawk == "7700"
	if home != nil {
		home.apply(&d, t)
	}
	return d
}

func (s *Server) aircraftDTOs(all []tracker.Track) []AircraftDTO {
	now, home := s.now(), s.home()
	out := make([]AircraftDTO, 0, len(all))
	for i := range all {
		d := toDTO(&all[i], now, home)
		ei := einsatz.Input{Hex: d.Hex, Callsign: d.Flight, Category: d.Category}
		if d.Squawk != "" {
			ei.Squawks = []string{d.Squawk}
		}
		if s.Lookup != nil {
			in := s.Lookup(d.Hex)
			d.Reg, d.Type, d.TypeDesc, d.ICAODesc, d.WTC, d.Country = in.Registration, in.TypeCode, in.TypeDesc, in.ICAODesc, in.WTC, in.Country
			d.Operator = in.Operator
			ei.Registration, ei.Operator, ei.Flags = in.Registration, in.Operator, in.MissionFlags()
		}
		d.Einsatz, d.EinsatzGrund = einsatz.Classify(ei)
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Hex < out[j].Hex })
	return out
}

func (s *Server) aircraft(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, s.aircraftDTOs(s.Tracker.All()))
}

// TrailDTO is returned by /api/aircraft/{hex}/trail.
type TrailDTO struct {
	Hex string `json:"hex"`
	// Points is [lat, lon, alt_m] per sample, oldest first; alt_m is null on the
	// ground or without altitude.
	Points [][3]*float64 `json:"points"`
}

// aircraftTrail serves GET /api/aircraft/{hex}/trail: the track of one live
// aircraft since first reception (at most tracker.HistMax).
func (s *Server) aircraftTrail(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/aircraft/"), "/")
	if r.Method != http.MethodGet || len(parts) != 2 || parts[1] != "trail" {
		http.NotFound(w, r)
		return
	}
	hist, ok := s.Tracker.History(parts[0])
	if !ok {
		http.NotFound(w, r)
		return
	}
	deg := func(v float32) *float64 { return ptr(math.Round(float64(v)*1e5) / 1e5) }
	out := TrailDTO{Hex: parts[0], Points: make([][3]*float64, len(hist))}
	for i, h := range hist {
		out.Points[i] = [3]*float64{deg(h.Lat), deg(h.Lon), nil}
		if h.HasAlt {
			out.Points[i][2] = ptr(math.Round(float64(h.AltM)))
		}
	}
	writeJSON(w, out)
}

// StreamEvent is the payload of one SSE "update" event.
type StreamEvent struct {
	Status   StatusDTO     `json:"status"`
	Aircraft []AircraftDTO `json:"aircraft"`
}

// stream sends one "update" event immediately and then once per second (SSE).
func (s *Server) stream(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming not supported", http.StatusInternalServerError)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	interval := s.StreamInterval
	if interval <= 0 {
		interval = time.Second
	}
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		all := s.Tracker.All()
		b, err := json.Marshal(StreamEvent{Status: s.statusDTO(r, all), Aircraft: s.aircraftDTOs(all)})
		if err != nil {
			return
		}
		if _, err := w.Write(append(append([]byte("event: update\ndata: "), b...), '\n', '\n')); err != nil {
			return
		}
		fl.Flush()
		select {
		case <-r.Context().Done():
			return
		case <-tick.C:
		}
	}
}

// alarms serves GET /api/alarms: the alarm log, newest first.
func (s *Server) alarms(w http.ResponseWriter, r *http.Request) {
	if s.Alarms == nil && s.AlarmList == nil {
		s.httpError(w, r, http.StatusNotFound, "err.web.not_available")
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	if s.AlarmList != nil {
		if l, err := s.AlarmList(); err == nil {
			if l == nil {
				l = []alarm.Entry{}
			}
			writeJSON(w, s.trAlarms(r, l))
			return
		}
	}
	if s.Alarms == nil {
		s.httpError(w, r, http.StatusServiceUnavailable, "err.web.alarms_unreachable")
		return
	}
	writeJSON(w, s.trAlarms(r, s.Alarms.List()))
}

// trAlarms translates the stored error texts of alarm log entries.
func (s *Server) trAlarms(r *http.Request, l []alarm.Entry) []alarm.Entry {
	for i := range l {
		l[i].Error = s.tr(r, l[i].Error)
	}
	return l
}
