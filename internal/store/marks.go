package store

import (
	"time"
)

// The kinds of marks: made by the user, or by the service for a change of the version, the receiver or its gain.
const (
	MarkUser     = "user"
	MarkVersion  = "version"
	MarkReceiver = "receiver"
	MarkGain     = "gain"
)

// Mark is a time in the reception curves with a short text: a packed message (i18n.PackKey) unless Kind is MarkUser.
type Mark struct {
	ID   int64
	TS   int64 // UTC seconds
	Kind string
	Text string
}

// maxMarks is how many marks of the service wait while metrics.db cannot be written.
const maxMarks = 100

// metricsDB is the open metrics.db; unlike currentMetrics it causes no write.
func (w *Writer) metricsDB() (*DB, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.mdb == nil {
		return nil, ErrNoDB
	}
	return w.mdb, nil
}

// Marks returns the marks from from up to, not including, to, oldest first.
func (w *Writer) Marks(from, to time.Time) ([]Mark, error) {
	db, err := w.metricsDB()
	if err != nil {
		return nil, err
	}
	rs, err := db.SQL.Query(`SELECT id, ts, kind, text FROM marks WHERE ts >= ? AND ts < ? ORDER BY ts, id`, from.Unix(), to.Unix())
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	var out []Mark
	for rs.Next() {
		var m Mark
		if err := rs.Scan(&m.ID, &m.TS, &m.Kind, &m.Text); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rs.Err()
}

// SaveMark stores a mark of the user at once: a new one (id 0), or time and text of the one with this id. found is
// false if there is none of the user with it.
func (w *Writer) SaveMark(id int64, at time.Time, text string) (found bool, err error) {
	db, err := w.metricsDB()
	if err != nil {
		return false, err
	}
	if id == 0 {
		return true, db.addMark(Mark{TS: at.Unix(), Kind: MarkUser, Text: text})
	}
	r, err := db.SQL.Exec(`UPDATE marks SET ts = ?, text = ? WHERE id = ? AND kind = ?`, at.Unix(), text, id, MarkUser)
	if err != nil {
		return false, err
	}
	n, err := r.RowsAffected()
	return n > 0, err
}

// DeleteMark removes a mark of any kind; one that is gone already is no error.
func (w *Writer) DeleteMark(id int64) error {
	db, err := w.metricsDB()
	if err == nil {
		_, err = db.SQL.Exec(`DELETE FROM marks WHERE id = ?`, id)
	}
	return err
}

func (d *DB) addMark(m Mark) error {
	_, err := d.SQL.Exec(`INSERT INTO marks(ts, kind, text) VALUES (?,?,?)`, m.TS, m.Kind, m.Text)
	return err
}

// AutoMark stores a mark of the service (packed text). While metrics.db cannot take it, it waits for the next write.
func (w *Writer) AutoMark(at time.Time, kind, packed string) {
	w.mu.Lock()
	w.marks = append(w.marks, Mark{TS: at.Unix(), Kind: kind, Text: packed})
	if n := len(w.marks) - maxMarks; n > 0 {
		w.marks = w.marks[n:]
	}
	w.mu.Unlock()
	w.writeMarks()
}

// writeMarks stores the waiting marks of the service; those it cannot store go on waiting.
func (w *Writer) writeMarks() {
	w.mu.Lock()
	db, ms := w.mdb, w.marks
	if db == nil || len(ms) == 0 {
		w.mu.Unlock()
		return
	}
	w.marks = nil
	w.mu.Unlock()
	for i, m := range ms {
		if err := db.addMark(m); err != nil {
			w.logf("mark: %v", err)
			w.mu.Lock()
			w.marks = append(append([]Mark(nil), ms[i:]...), w.marks...)
			w.mu.Unlock()
			return
		}
	}
}
