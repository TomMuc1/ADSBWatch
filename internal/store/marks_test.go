package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"adsbwatch/internal/i18n"
)

// Schema 5 to 6 of metrics.db: the marks come, figures and events stay.
func TestMigrationMetricsV5ToV6(t *testing.T) {
	p := filepath.Join(t.TempDir(), MetricsFileName)
	saved := metricsMigrations
	metricsMigrations = saved[:5]
	d, err := OpenMetrics(p)
	metricsMigrations = saved
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO q60(ts, span_s, old, messages, pos_adsb, pos_mlat) VALUES (3600, 3600, 0, 11, 1, 0), (0, 3600, 1, 12, 1, 0)`,
		`INSERT INTO q1(ts, span_s, old, messages, pos_adsb, pos_mlat) VALUES (3660, 60, 0, 7, 1, 0)`,
		`INSERT INTO q1_ext(ts, data) VALUES (3600, x'01')`,
		`INSERT INTO events(ts, level, message) VALUES (1000, 'info', 'x')`,
		`INSERT INTO meta(key, value) VALUES ('count_start', '5')`,
	} {
		if _, err := d.SQL.Exec(q); err != nil {
			t.Fatal(q, err)
		}
	}
	d.Close()
	if d, err = OpenMetrics(p); err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if v, _ := d.Version(); v != 6 || v != MetricsSchemaVersion() {
		t.Fatalf("version %d", v)
	}
	for q, want := range map[string]int{`SELECT SUM(messages) FROM q60`: 23, `SELECT SUM(messages) FROM q1`: 7, `SELECT COUNT(*) FROM q1_ext`: 1,
		`SELECT COUNT(*) FROM events`: 1, `SELECT COUNT(*) FROM meta`: 1, `SELECT COUNT(*) FROM marks`: 0} {
		if n := count(t, d, q); n != want {
			t.Errorf("%s: %d, want %d", q, n, want)
		}
	}
}

func TestMarks(t *testing.T) {
	w, _ := newW(t)
	at := t0
	// Before metrics.db is open the marks of the service wait, those of the user are refused.
	w.AutoMark(at, MarkVersion, i18n.PackKey("mark.version", "version", "2.1.0"))
	if _, err := w.SaveMark(0, at, "x"); err != ErrNoDB {
		t.Fatalf("without a database: %v", err)
	}
	if err := w.Flush(at); err != nil {
		t.Fatal(err)
	}
	if ok, err := w.SaveMark(0, at.Add(-48*time.Hour), "Antenne <b>getauscht</b>"); err != nil || !ok {
		t.Fatal(ok, err)
	}
	all := func() []Mark {
		ms, err := w.Marks(time.Unix(0, 0), at.Add(time.Second))
		if err != nil {
			t.Fatal(err)
		}
		return ms
	}
	ms := all()
	if len(ms) != 2 || ms[0].Kind != MarkUser || ms[0].Text != "Antenne <b>getauscht</b>" || ms[1].Kind != MarkVersion || ms[1].TS != at.Unix() {
		t.Fatalf("%+v", ms)
	}
	if ms, _ := w.Marks(at.Add(-time.Hour), at); len(ms) != 0 {
		t.Errorf("the end does not belong to the span: %+v", ms)
	}
	// Changed are only those of the user.
	if ok, err := w.SaveMark(ms[0].ID, at.Add(-time.Hour), "neu"); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if ok, err := w.SaveMark(ms[1].ID, at, "neu"); err != nil || ok {
		t.Fatalf("a mark of the service was changed: %v %v", ok, err)
	}
	if ok, _ := w.SaveMark(999, at, "neu"); ok {
		t.Error("changed a mark that does not exist")
	}
	if ms = all(); ms[0].Text != "neu" || ms[0].TS != at.Add(-time.Hour).Unix() || i18n.Unpack("en", ms[1].Text) != "ADSBWatch 2.1.0" {
		t.Fatalf("%+v", ms)
	}
	// They are part of a backup.
	dst := filepath.Join(t.TempDir(), "copy.db")
	if err := w.CopyMetricsTo(context.Background(), dst); err != nil {
		t.Fatal(err)
	}
	c, err := OpenMetrics(dst)
	if err != nil {
		t.Fatal(err)
	}
	if n := count(t, c, `SELECT COUNT(*) FROM marks`); n != 2 {
		t.Errorf("%d marks in the copy", n)
	}
	c.Close()
	if err := w.DeleteMark(ms[1].ID); err != nil {
		t.Fatal(err)
	}
	if ms = all(); len(ms) != 1 {
		t.Errorf("%+v", ms)
	}
}
