package store

import (
	"bufio"
	"database/sql"
	"encoding/json"
	"os"
	"strings"
	"time"

	"adsbwatch/internal/i18n"
)

// MaxAlarmQueue limits alarm log entries kept in memory while the database is unreachable.
const MaxAlarmQueue = 2000

// ErrNoDB means the database is not open right now.
var ErrNoDB = i18n.E("err.db.unreachable")

// AlarmRec is one alarm log row (SPEC 7/8). PassID is nil when no zone pass matches.
type AlarmRec struct {
	ID         int64
	PassID     *int64
	Rule       string
	Aircraft   string
	Hex        string
	TS         time.Time // time of this delivery attempt
	Trigger    time.Time // when the rule fired (zero for system entries)
	Recipients []string
	Status     string
	Attempt    int
	Error      string

	// The aircraft when the rule fired. Einsatz is the mission code of einsatz.Classify.
	Callsign, Registration string
	Einsatz, EinsatzGrund  string

	// Lowest flight altitude and smallest distance of the zone pass, read by ListAlarms; nil
	// without a pass.
	MinHeightM, MinDistM *float64
}

// AddAlarm queues an alarm log entry for the next Flush; the zone pass is looked up then.
func (w *Writer) AddAlarm(a AlarmRec) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.alarms) >= MaxAlarmQueue {
		w.alarms = w.alarms[1:]
	}
	w.alarms = append(w.alarms, a)
}

// writeAlarmsTx stores alarms in tx, linking each to the pass of the same aircraft that
// was active at trigger time, and marks that pass alarm_sent when the mail went out.
func writeAlarmsTx(tx *sql.Tx, alarms []AlarmRec) error {
	for _, a := range alarms {
		if err := insertAlarm(tx, a); err != nil {
			return err
		}
	}
	return nil
}

func insertAlarm(tx *sql.Tx, a AlarmRec) error {
	var passID any
	if a.PassID != nil {
		passID = *a.PassID
	} else if a.Hex != "" && !a.Trigger.IsZero() {
		t := a.Trigger.UnixMilli()
		var id int64
		err := tx.QueryRow(`SELECT id FROM passes WHERE hex=? AND first_ts<=? AND COALESCE(last_ts,?)>=? ORDER BY first_ts DESC LIMIT 1`,
			strings.ToLower(a.Hex), t, t, t-60000).Scan(&id)
		switch {
		case err == nil:
			passID = id
		case err != sql.ErrNoRows:
			return err
		}
	}
	// einsatz is stored even if empty: NULL marks rows from before schema 7.
	if _, err := tx.Exec(`INSERT INTO alarms(pass_id, rule_name, ts, recipients, status, error, aircraft, hex, attempt, trigger_ts,
		callsign, registration, einsatz, einsatz_grund) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		passID, a.Rule, a.TS.UnixMilli(), join(a.Recipients), a.Status, ns(a.Error), ns(a.Aircraft), ns(a.Hex), a.Attempt,
		ms(a.Trigger), ns(a.Callsign), ns(a.Registration), a.Einsatz, a.EinsatzGrund); err != nil {
		return err
	}
	if passID != nil && (a.Status == "sent" || a.Status == "gesendet") { // "gesendet": older logs
		if _, err := tx.Exec(`UPDATE passes SET alarm_sent=1 WHERE id=?`, passID); err != nil {
			return err
		}
	}
	return nil
}

// AlarmPaging chooses a page of the alarm log. Sort is a key of alarmSorts ("" = time).
type AlarmPaging struct {
	Sort          string
	Desc          bool
	Page, PerPage int // Page counts from 0
}

// alarmSorts are the columns the alarm log can be sorted by; empty values become NULL.
var alarmSorts = map[string]string{
	"time":         "a.ts",
	"rule":         "NULLIF(a.rule_name,'') COLLATE NOCASE",
	"callsign":     "COALESCE(NULLIF(a.callsign,''), NULLIF(p.callsign,''), NULLIF(a.hex,'')) COLLATE NOCASE",
	"registration": "COALESCE(NULLIF(a.registration,''), NULLIF(p.registration,'')) COLLATE NOCASE",
	"mission":      "NULLIF(CASE WHEN a.einsatz IS NULL THEN p.einsatz ELSE a.einsatz END, '')",
	"alt":          "p.min_height_m",
	"dist":         "p.min_dist_m",
	"recipients":   "NULLIF(a.recipients,'') COLLATE NOCASE",
	"status":       "NULLIF(a.status,'')",
	"attempt":      "NULLIF(a.attempt,0)",
	"error":        "NULLIF(a.error,'') COLLATE NOCASE",
	"pass":         "a.pass_id",
}

// ValidAlarmSort reports whether the alarm log can be sorted by s.
func ValidAlarmSort(s string) bool { return s == "" || alarmSorts[s] != "" }

// ListAlarms returns one page of the alarm log and the number of all entries.
// Callsign, registration and mission that an alarm does not have come from its zone pass;
// an empty mission stays empty, only rows from before schema 7 take the one of the pass.
// It needs an open database; it never opens one itself.
func (w *Writer) ListAlarms(pg AlarmPaging) ([]AlarmRec, int, error) {
	w.flushSoon()
	w.mu.Lock()
	db := w.db
	w.mu.Unlock()
	if db == nil {
		return nil, 0, ErrNoDB
	}
	var total int
	if err := db.SQL.QueryRow(`SELECT COUNT(*) FROM alarms`).Scan(&total); err != nil {
		return nil, 0, err
	}
	// By time the index alarms_ts gives the order. Otherwise missing values come last in both
	// directions and equal ones newest first.
	dir := " " + dirSQL(pg.Desc)
	order := "a.ts" + dir + ", a.id" + dir
	if col := alarmSorts[pg.Sort]; pg.Sort != "" && pg.Sort != "time" {
		order = col + dir + " NULLS LAST, a.ts DESC, a.id DESC"
	}
	page := ` ORDER BY ` + order + ` LIMIT ? OFFSET ?`
	if !strings.Contains(order, "p.") {
		// The entries of the page first: else the overflight of every entry before it would be read, too.
		page = ` WHERE a.id IN (SELECT a.id FROM alarms a` + page + `) ORDER BY ` + order
	}
	rows, err := db.SQL.Query(`SELECT a.id, a.pass_id, COALESCE(a.rule_name,''), COALESCE(a.aircraft,''), COALESCE(a.hex,''), a.ts, a.trigger_ts,
		COALESCE(a.recipients,''), COALESCE(a.status,''), COALESCE(a.attempt,0), COALESCE(a.error,''),
		COALESCE(NULLIF(a.callsign,''), p.callsign, ''), COALESCE(NULLIF(a.registration,''), p.registration, ''),
		COALESCE(CASE WHEN a.einsatz IS NULL THEN p.einsatz ELSE a.einsatz END, ''),
		COALESCE(CASE WHEN a.einsatz IS NULL THEN p.einsatz_grund ELSE a.einsatz_grund END, ''),
		p.min_height_m, p.min_dist_m
		FROM alarms a LEFT JOIN passes p ON p.id = a.pass_id`+page,
		pg.PerPage, pg.Page*pg.PerPage)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	l, err := scanAlarms(rows)
	return l, total, err
}

func scanAlarms(rows *sql.Rows) ([]AlarmRec, error) {
	out := []AlarmRec{}
	for rows.Next() {
		var a AlarmRec
		var pid, trig sql.NullInt64
		var ts int64
		var rcpt string
		if err := rows.Scan(&a.ID, &pid, &a.Rule, &a.Aircraft, &a.Hex, &ts, &trig, &rcpt, &a.Status, &a.Attempt, &a.Error,
			&a.Callsign, &a.Registration, &a.Einsatz, &a.EinsatzGrund, &a.MinHeightM, &a.MinDistM); err != nil {
			return nil, err
		}
		if pid.Valid {
			a.PassID = &pid.Int64
		}
		a.TS = time.UnixMilli(ts)
		if trig.Valid {
			a.Trigger = time.UnixMilli(trig.Int64)
		}
		if rcpt != "" {
			a.Recipients = strings.Split(rcpt, ",")
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// legacyEntry is a line of the phase-3 file alarmlog.ndjson.
type legacyEntry struct {
	Time       time.Time `json:"time"`
	Rule       string    `json:"rule"`
	Aircraft   string    `json:"aircraft"`
	Hex        string    `json:"hex"`
	Recipients []string  `json:"recipients"`
	Status     string    `json:"status"`
	Attempt    int       `json:"attempt"`
	Error      string    `json:"error"`
}

// importLegacy moves the phase-3 alarm file into the table once: after a successful import the
// file is renamed to <name>.imported, so it is never read twice. Called with w.io held.
func (w *Writer) importLegacy() {
	if w.Legacy == "" {
		return
	}
	f, err := os.Open(w.Legacy)
	if err != nil {
		return // nothing to import
	}
	var recs []AlarmRec
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		var e legacyEntry
		if json.Unmarshal(sc.Bytes(), &e) != nil {
			continue
		}
		recs = append(recs, AlarmRec{Rule: e.Rule, Aircraft: e.Aircraft, Hex: e.Hex, TS: e.Time,
			Recipients: e.Recipients, Status: e.Status, Attempt: e.Attempt, Error: e.Error})
	}
	scErr := sc.Err()
	f.Close()
	if scErr != nil {
		w.logf("alert log import: %v", scErr)
		return
	}
	tx, err := w.db.SQL.Begin()
	if err == nil {
		defer tx.Rollback()
		for _, a := range recs {
			if err = insertAlarm(tx, a); err != nil {
				break
			}
		}
		if err == nil {
			err = tx.Commit()
		}
	}
	if err != nil {
		w.logf("alert log import failed: %v", err)
		return
	}
	if err := os.Rename(w.Legacy, w.Legacy+".imported"); err != nil {
		w.logf("could not rename alert log file: %v", err)
		return
	}
	w.SystemEvent(time.Now(), "info", i18n.PackKey("event.alarmlog_imported", "n", len(recs)))
}
