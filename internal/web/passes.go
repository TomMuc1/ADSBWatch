package web

import (
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"adsbwatch/internal/acdb"
	"adsbwatch/internal/config"
	"adsbwatch/internal/i18n"
	"adsbwatch/internal/reflist"
	"adsbwatch/internal/store"
)

// location is the configured time zone; without settings that of the system.
func (s *Server) location() *time.Location {
	var c config.Config
	if s.Config != nil {
		c = s.Config.Get()
	}
	return c.Location()
}

// parseTime accepts YYYY-MM-DD, YYYY-MM-DDTHH:MM[:SS] (in loc), RFC 3339 or Unix
// milliseconds. A bare date as end of a range means "through that day".
func parseTime(s string, endOfRange bool, loc *time.Location) (time.Time, error) {
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return time.UnixMilli(n), nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	for _, layout := range []string{"2006-01-02T15:04:05", "2006-01-02T15:04"} {
		if t, err := time.ParseInLocation(layout, s, loc); err == nil {
			return t, nil
		}
	}
	if t, err := time.ParseInLocation("2006-01-02", s, loc); err == nil {
		if endOfRange {
			t = t.AddDate(0, 0, 1)
		}
		return t, nil
	}
	return time.Time{}, i18n.E("err.search.date", "value", s)
}

func floatParam(q map[string][]string, name string) (*float64, error) {
	v := ""
	if l := q[name]; len(l) > 0 {
		v = strings.TrimSpace(strings.Replace(l[0], ",", ".", 1))
	}
	if v == "" {
		return nil, nil
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || f != f {
		return nil, i18n.E("err.search.number", "value", v)
	}
	return &f, nil
}

// passFilter reads the search parameters of /api/passes.
func passFilter(r *http.Request, loc *time.Location) (f store.PassFilter, err error) {
	q := r.URL.Query()
	f.Callsign, f.Hex = strings.TrimSpace(q.Get("callsign")), strings.TrimSpace(q.Get("hex"))
	f.Registration, f.Type = strings.TrimSpace(q.Get("reg")), strings.TrimSpace(q.Get("type"))
	f.OnlyAlarm, f.OnlyEmergency = q.Get("alarm") == "1", q.Get("emergency") == "1"
	switch e := q.Get("einsatz"); e {
	case "", "any", "mil", "gov":
		f.Einsatz = e
	default:
		return f, fmt.Errorf("invalid mission filter %q (any, mil, gov)", e)
	}
	if s := q.Get("from"); s != "" {
		if f.From, err = parseTime(s, false, loc); err != nil {
			return
		}
	}
	if s := q.Get("to"); s != "" {
		if f.To, err = parseTime(s, true, loc); err != nil {
			return
		}
	}
	var km *float64
	if km, err = floatParam(q, "max_dist_km"); err != nil {
		return
	}
	if km != nil {
		m := *km * 1000
		f.MaxDistM = &m
	}
	f.MaxHeightM, err = floatParam(q, "max_height_m")
	return
}

// curConfig returns the current configuration (defaults when none is attached, e.g. in tests).
func (s *Server) curConfig() config.Config {
	if s.Config == nil {
		return config.Default()
	}
	return s.Config.Get()
}

func (s *Server) openDB(w http.ResponseWriter, r *http.Request) *store.DB {
	if s.DB == nil {
		s.httpError(w, r, http.StatusNotFound, "err.web.not_available")
		return nil
	}
	db, err := s.DB()
	if err != nil {
		s.httpError(w, r, http.StatusServiceUnavailable, "err.db.unreachable")
		return nil
	}
	return db
}

// currentDB is the database with everything that was waiting; for answers that are kept or
// handed on (statistics, export) and must not miss the last hour.
func (s *Server) currentDB() (*store.DB, error) {
	if s.CurrentDB != nil {
		return s.CurrentDB()
	}
	return s.DB()
}

func (s *Server) dbFail(w http.ResponseWriter, r *http.Request, err error) {
	s.httpError(w, r, http.StatusInternalServerError, "err.db.error", "error", err)
}

// passes serves GET /api/passes (search, paged) and ?format=csv (all matches, in time order).
func (s *Server) passes(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	f, err := passFilter(r, s.location())
	if err != nil {
		http.Error(w, s.msg(r, err), http.StatusBadRequest)
		return
	}
	q := r.URL.Query()
	sort, desc := q.Get("sort"), q.Get("order") != "asc"
	if sort != "" && !store.ValidSort(sort) {
		http.Error(w, "unknown sort order", http.StatusBadRequest)
		return
	}
	page := 0
	if v := q.Get("page"); v != "" {
		if page, err = strconv.Atoi(v); err != nil || page < 1 {
			http.Error(w, "invalid page", http.StatusBadRequest)
			return
		}
		page--
	}
	var after, before *store.PassKey
	for _, k := range []struct {
		name string
		to   **store.PassKey
	}{{"after", &after}, {"before", &before}} {
		if v := q.Get(k.name); v != "" {
			key, err := store.ParsePassKey(v)
			if err != nil {
				http.Error(w, "invalid "+k.name, http.StatusBadRequest)
				return
			}
			*k.to = &key
		}
	}
	db := s.openDB(w, r)
	if db == nil {
		return
	}
	if q.Get("format") == "csv" {
		if db, err = s.currentDB(); err != nil {
			s.httpError(w, r, http.StatusServiceUnavailable, "err.db.unreachable")
			return
		}
		s.exportPasses(w, r, db, f, desc)
		return
	}
	l, err := db.ListPasses(r.Context(), f, store.PassPaging{Sort: sort, Desc: desc, PerPage: store.PerPage, Page: page, After: after, Before: before})
	if err == store.ErrSortTooMany {
		http.Error(w, s.msg(r, err), http.StatusBadRequest)
		return
	} else if r.Context().Err() != nil {
		return // the browser has gone
	} else if err != nil {
		s.dbFail(w, r, err)
		return
	}
	// Paging by time uses keys; every other sort uses page numbers.
	reply := map[string]interface{}{"total": l.Total, "more": l.More, "per_page": store.PerPage, "passes": l.Passes}
	if sort == "" || sort == "first_ts" {
		reply["prev"], reply["next"] = keyString(l.Prev), keyString(l.Next)
	} else {
		reply["page"] = page + 1
	}
	writeJSON(w, reply)
}

// keyString is the API form of a page key; nil when there is no such page.
func keyString(k *store.PassKey) interface{} {
	if k == nil {
		return nil
	}
	return k.String()
}

// exportPasses writes all matches as CSV in time order (the sort of the list does not apply), read in blocks.
func (s *Server) exportPasses(w http.ResponseWriter, r *http.Request, db *store.DB, f store.PassFilter, desc bool) {
	var c *csv.Writer
	err := db.ExportPasses(r.Context(), f, desc, func(list []store.Pass) error {
		if c == nil {
			c = startPassCSV(w)
		}
		writePassRows(c, list, s.location())
		return c.Error()
	})
	if err != nil {
		if c != nil {
			panic(http.ErrAbortHandler) // part of the file is out: make the download fail instead of ending it quietly
		}
		if r.Context().Err() == nil {
			s.dbFail(w, r, err)
		}
		return
	}
	if c == nil {
		c = startPassCSV(w)
	}
	c.Flush()
}

// passItem serves /api/passes/lookup, /api/passes/{id} and /api/passes/{id}/track.
func (s *Server) passItem(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/api/passes/")
	db := s.openDB(w, r)
	if db == nil {
		return
	}
	if rest == "lookup" { // mail link: hex + trigger time -> pass
		ts, err := parseTime(r.URL.Query().Get("ts"), false, s.location())
		hex := r.URL.Query().Get("hex")
		if err != nil || hex == "" {
			http.Error(w, "hex and ts required", http.StatusBadRequest)
			return
		}
		p, err := db.FindPass(hex, ts)
		if err == sql.ErrNoRows { // the mail can be faster than the write
			newest := s.currentDB
			if s.NewestDB != nil {
				newest = s.NewestDB
			}
			if db, err = newest(); err != nil {
				s.httpError(w, r, http.StatusServiceUnavailable, "err.db.unreachable")
				return
			}
			p, err = db.FindPass(hex, ts)
		}
		if err == sql.ErrNoRows {
			s.httpError(w, r, http.StatusNotFound, "err.search.no_match")
			return
		} else if err != nil {
			s.dbFail(w, r, err)
			return
		}
		writeJSON(w, p)
		return
	}
	idStr, sub := rest, ""
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		idStr, sub = rest[:i], rest[i+1:]
	}
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil || (sub != "" && sub != "track") {
		http.NotFound(w, r)
		return
	}
	p, err := db.GetPass(id)
	if err == sql.ErrNoRows {
		s.httpError(w, r, http.StatusNotFound, "err.search.not_found")
		return
	} else if err != nil {
		s.dbFail(w, r, err)
		return
	}
	if sub == "" {
		al, err := db.PassAlarms(id)
		if err != nil {
			s.dbFail(w, r, err)
			return
		}
		type alarmDTO struct {
			Time       int64    `json:"time"`
			Rule       string   `json:"rule"`
			Recipients []string `json:"recipients"`
			Status     string   `json:"status"`
			Attempt    int      `json:"attempt"`
			Error      string   `json:"error,omitempty"`
		}
		out := make([]alarmDTO, 0, len(al))
		for _, a := range al {
			out = append(out, alarmDTO{a.TS.UnixMilli(), a.Rule, a.Recipients, a.Status, a.Attempt, s.tr(r, a.Error)})
		}
		writeJSON(w, map[string]interface{}{"pass": p, "alarms": out})
		return
	}
	track, err := db.PassTrack(id)
	if err != nil {
		s.dbFail(w, r, err)
		return
	}
	switch r.URL.Query().Get("format") {
	case "gpx":
		writeGPX(w, p, track)
	case "csv":
		writeTrackCSV(w, p, track, s.location())
	case "", "json":
		writeJSON(w, map[string]interface{}{"pass": p, "positions": track})
	default:
		http.Error(w, "format: json, csv or gpx", http.StatusBadRequest)
	}
}

// csvText neutralises spreadsheet formulas in text taken from radio data.
func csvText(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}

func iso(ms int64, loc *time.Location) string {
	if ms == 0 {
		return ""
	}
	return time.UnixMilli(ms).In(loc).Format("2006-01-02 15:04:05")
}

func num(p *float64, dec int) string {
	if p == nil {
		return ""
	}
	return strconv.FormatFloat(*p, 'f', dec, 64)
}

func inum(p *int64) string {
	if p == nil {
		return ""
	}
	return strconv.FormatInt(*p, 10)
}

func csvHeaders(w http.ResponseWriter, name string) {
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Header().Set("Cache-Control", "no-store")
}

func startPassCSV(w http.ResponseWriter) *csv.Writer {
	csvHeaders(w, "overflights.csv")
	c := csv.NewWriter(w)
	// Column names are English and fixed (machine-readable), independent of the UI language.
	c.Write([]string{"id", "first_seen", "last_seen", "hex", "callsign", "registration", "type", "category",
		"min_distance_m", "min_altitude_m", "max_altitude_m", "source", "emergency", "squawk", "alert", "positions", "mission", "mission_reason"})
	return c
}

func writePassRows(c *csv.Writer, list []store.Pass, loc *time.Location) {
	for _, p := range list {
		c.Write([]string{strconv.FormatInt(p.ID, 10), iso(p.FirstTS, loc), iso(p.LastTS, loc), csvText(p.Hex), csvText(p.Callsign),
			csvText(p.Registration), csvText(p.TypeCode), csvText(p.Category), num(p.MinDistM, 0), num(p.MinHeightM, 0), num(p.MaxHeightM, 0), csvText(p.Sources),
			yn(p.Emergency), csvText(strings.Join(p.Squawks, " ")), yn(p.Alarm), strconv.Itoa(p.PositionCount),
			csvText(p.Einsatz), csvText(p.EinsatzGrund)})
	}
	c.Flush()
}

func yn(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

func writeTrackCSV(w http.ResponseWriter, p store.Pass, track []store.Position, loc *time.Location) {
	csvHeaders(w, fmt.Sprintf("track-%d-%s.csv", p.ID, safeName(p.Hex)))
	c := csv.NewWriter(w)
	c.Write([]string{"time", "lat", "lon", "alt_baro_ft", "alt_gps_ft", "altitude_m", "altitude_source", "distance_m",
		"speed_kt", "track", "vertical_rate_fpm", "squawk", "rssi", "source"})
	for _, t := range track {
		c.Write([]string{iso(t.TS, loc), strconv.FormatFloat(t.Lat, 'f', 6, 64), strconv.FormatFloat(t.Lon, 'f', 6, 64),
			inum(t.AltBaroFt), inum(t.AltGeomFt), num(t.HeightM, 1), csvText(t.HeightSrc), num(t.DistM, 0), num(t.GSKt, 0), num(t.Track, 0),
			inum(t.VRateFpm), csvText(t.Squawk), num(t.RSSI, 1), csvText(t.Src)})
	}
	c.Flush()
}

func safeName(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			return r
		}
		return '_'
	}, s)
}

func xmlEsc(s string) string {
	var b strings.Builder
	xml.EscapeText(&b, []byte(s))
	return b.String()
}

// writeGPX writes the track as GPX 1.1 (elevation = GPS altitude, else barometric, in metres).
func writeGPX(w http.ResponseWriter, p store.Pass, track []store.Position) {
	w.Header().Set("Content-Type", "application/gpx+xml; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="track-%d-%s.gpx"`, p.ID, safeName(p.Hex)))
	w.Header().Set("Cache-Control", "no-store")
	name := p.Callsign
	if name == "" {
		name = strings.ToUpper(p.Hex)
	}
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<gpx version="1.1" creator="ADSBWatch" xmlns="http://www.topografix.com/GPX/1/1">` + "\n")
	fmt.Fprintf(&b, "<trk><name>%s</name><trkseg>\n", xmlEsc(name+" "+strings.ToUpper(p.Hex)))
	for _, t := range track {
		fmt.Fprintf(&b, `<trkpt lat="%.6f" lon="%.6f">`, t.Lat, t.Lon)
		switch {
		case t.AltGeomFt != nil:
			fmt.Fprintf(&b, "<ele>%.1f</ele>", float64(*t.AltGeomFt)*0.3048)
		case t.AltBaroFt != nil:
			fmt.Fprintf(&b, "<ele>%.1f</ele>", float64(*t.AltBaroFt)*0.3048)
		}
		fmt.Fprintf(&b, "<time>%s</time></trkpt>\n", time.UnixMilli(t.TS).UTC().Format("2006-01-02T15:04:05.000Z"))
	}
	b.WriteString("</trkseg></trk></gpx>\n")
	w.Write([]byte(b.String()))
}

// errStatsNoDB marks a computation that failed because the database could not be opened.
var errStatsNoDB = errors.New("database unreachable")

// stats serves GET /api/stats?range=30d (and ?units= like the pages) from the cache; a hit
// does not touch the database.
func (s *Server) stats(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	rng := r.URL.Query().Get("range")
	if rng == "" {
		rng = store.Range30d
	}
	if !store.ValidRange(rng) {
		http.Error(w, "range: 24h, 7d, 30d, 90d, 1y or max", http.StatusBadRequest)
		return
	}
	if s.DB == nil {
		s.httpError(w, r, http.StatusNotFound, "err.web.not_available")
		return
	}
	path := ""
	if s.Config != nil {
		path = s.Config.DBPath()
	}
	system, now, loc := s.units(r), s.now(), s.location()
	e := s.statsCache.get(path, statsKey{rng, system, loc.String()}, now, func(ctx context.Context) (statsReply, bool, error) {
		db, err := s.currentDB()
		if err != nil {
			return statsReply{}, false, errStatsNoDB
		}
		var rep statsReply
		rep.Stats, err = db.Stats(ctx, now, loc, rng, system)
		// Right after a change of the path the old database may still be the open one.
		return rep, path == "" || db.Path == path, err
	})
	defer s.statsCache.leave(e)
	select {
	case <-e.done:
	case <-r.Context().Done():
		return
	}
	switch {
	case e.err == errStatsNoDB:
		s.httpError(w, r, http.StatusServiceUnavailable, "err.db.unreachable")
	case e.err != nil:
		s.dbFail(w, r, e.err)
	default:
		writeJSON(w, e.reply)
	}
}

// dbFile is one database file on the status page. Bytes is nil if the file does not exist.
type dbFile struct {
	Name  string `json:"name"`
	Bytes *int64 `json:"bytes,omitempty"`
}

// listFile adds the state of the aircraft list; time and number are set only while one is loaded.
type listFile struct {
	dbFile
	Loaded  bool  `json:"loaded"`
	TimeMs  int64 `json:"time_ms,omitempty"`
	Entries int   `json:"entries,omitempty"`
}

type dbFiles struct {
	Dir         string   `json:"dir"`
	Overflights dbFile   `json:"overflights"`
	Metrics     dbFile   `json:"metrics"`
	Aircraft    dbFile   `json:"aircraft"`
	List        listFile `json:"list"`
}

func statFile(path string) dbFile {
	f := dbFile{Name: filepath.Base(path)}
	if n, ok := store.FileSize(path); ok {
		f.Bytes = &n
	}
	return f
}

// files describes the four database files; path is the overflight database.
func (s *Server) files(path string) dbFiles {
	dir := filepath.Dir(path)
	f := dbFiles{Dir: dir, Overflights: statFile(path), Metrics: statFile(store.MetricsPath(path)),
		Aircraft: statFile(filepath.Join(dir, acdb.FileName)),
		List:     listFile{dbFile: statFile(filepath.Join(dir, reflist.FileName))}}
	if s.RefList != nil {
		if st := s.RefList.State(); st.Loaded {
			f.List.Loaded, f.List.TimeMs, f.List.Entries = true, st.Origin.TimeMs(), st.Origin.Entries
		}
	}
	return f
}

// system serves GET /api/system: process, database files, free space, recent system events and,
// on Linux, the values of the computer ("pi").
func (s *Server) system(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	out := map[string]interface{}{
		"version": s.Version, "go_version": runtime.Version(), "uptime_s": int64(s.now().Sub(s.Started).Seconds()),
		"mem_sys_bytes": ms.Sys, "mem_heap_bytes": ms.HeapAlloc, "goroutines": runtime.NumGoroutine(),
	}
	path := ""
	if s.DBStatus != nil {
		path = s.DBStatus().Path
	}
	if path == "" && s.Config != nil {
		path = s.Config.DBPath()
	}
	if path != "" {
		d := store.Disk(path)
		d.Error = s.tr(r, d.Error)
		out["disk"] = d
		out["files"] = s.files(path)
		if c := s.checkResult(); c != nil {
			out["check"] = c
		}
	}
	out["jobs"] = s.workJobs()
	events := []store.Event{}
	if s.Events != nil {
		ev, err := s.Events(EventsAll)
		if err == nil && s.ImportantEvents != nil {
			var imp []store.Event
			if imp, err = s.ImportantEvents(EventsImportant); err == nil {
				ev = mergeEvents(ev, imp)
			}
		}
		if err == nil {
			for i := range ev {
				ev[i].Message = s.tr(r, ev[i].Message)
			}
			events = ev
		} else {
			out["events_error"] = s.msg(r, err)
		}
	}
	out["events"] = events
	if s.EventCounts != nil {
		if c, err := s.EventCounts(s.now().Add(-7 * 24 * time.Hour)); err == nil {
			out["events_summary"] = c
		}
	}
	if s.ACStats != nil {
		st := s.ACStats()
		st.Error, st.FileError = s.tr(r, st.Error), s.tr(r, st.FileError)
		out["acdb"] = st
	}
	if s.System != nil {
		if v := s.System(); v != nil {
			out["pi"] = v
		}
	}
	writeJSON(w, out)
}

// Lengths of the event list of /api/system: the newest of all levels plus the newest warnings
// and errors, so that many infos cannot push those out.
const (
	EventsAll       = 200
	EventsImportant = 50
)

// mergeEvents joins two lists that are each newest first, without the entries both contain:
// an event that occurs k times in one list and m times in the other is kept max(k, m) times.
func mergeEvents(a, b []store.Event) []store.Event {
	count := map[store.Event]int{}
	for _, e := range a {
		count[e]++
	}
	out := append([]store.Event{}, a...)
	for _, e := range b {
		if count[e] > 0 {
			count[e]--
			continue
		}
		out = append(out, e)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].TS > out[j].TS })
	return out
}
