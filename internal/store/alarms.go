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

// writeAlarmsTx stores queued alarms in tx, linking each to the pass of the same aircraft that
// was active at trigger time, and marks that pass alarm_sent when the mail went out.
func (w *Writer) writeAlarmsTx(tx *sql.Tx) error {
	for _, a := range w.alarms {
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
		err := tx.QueryRow(`SELECT id FROM passes WHERE lower(hex)=? AND first_ts<=? AND COALESCE(last_ts,?)>=? ORDER BY first_ts DESC LIMIT 1`,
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

// ListAlarms returns the newest limit alarm entries from the database, newest first.
// Callsign, registration and mission that an alarm does not have come from its zone pass;
// an empty mission stays empty, only rows from before schema 7 take the one of the pass.
// It needs an open database; it never opens one itself.
func (w *Writer) ListAlarms(limit int) ([]AlarmRec, error) {
	w.flushIfPending()
	w.mu.Lock()
	db := w.db
	w.mu.Unlock()
	if db == nil {
		return nil, ErrNoDB
	}
	rows, err := db.SQL.Query(`SELECT a.id, a.pass_id, COALESCE(a.rule_name,''), COALESCE(a.aircraft,''), COALESCE(a.hex,''), a.ts, a.trigger_ts,
		COALESCE(a.recipients,''), COALESCE(a.status,''), COALESCE(a.attempt,0), COALESCE(a.error,''),
		COALESCE(NULLIF(a.callsign,''), p.callsign, ''), COALESCE(NULLIF(a.registration,''), p.registration, ''),
		COALESCE(CASE WHEN a.einsatz IS NULL THEN p.einsatz ELSE a.einsatz END, ''),
		COALESCE(CASE WHEN a.einsatz IS NULL THEN p.einsatz_grund ELSE a.einsatz_grund END, ''),
		p.min_height_m, p.min_dist_m
		FROM alarms a LEFT JOIN passes p ON p.id = a.pass_id ORDER BY a.ts DESC, a.id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanAlarms(rows)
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
// file is renamed to <name>.imported, so it is never read twice. Called with w.mu held.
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
	w.sysEvent(time.Now(), "info", i18n.PackKey("event.alarmlog_imported", "n", len(recs)))
}
