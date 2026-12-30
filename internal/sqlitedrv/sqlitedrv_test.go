package sqlitedrv

import (
	"context"
	"database/sql"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestSplit(t *testing.T) {
	clean, p := split("file:/x/a.db?mode=ro&_pragma=busy_timeout(2000)&_pragma=journal_mode(WAL)")
	if clean != "file:/x/a.db?mode=ro" || !reflect.DeepEqual(p, []string{"busy_timeout(2000)", "journal_mode(WAL)"}) {
		t.Fatalf("got %q %v", clean, p)
	}
	clean, p = split("file:/x/a.db?_pragma=foreign_keys(1)")
	if clean != "file:/x/a.db" || len(p) != 1 {
		t.Fatalf("got %q %v", clean, p)
	}
}

// Every connection of the pool must carry the pragmas of the DSN.
func TestPragmasOnEveryConnection(t *testing.T) {
	dsn := "file:" + filepath.Join(t.TempDir(), "t.db") +
		"?_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	var conns []*sql.Conn
	for i := 0; i < 4; i++ {
		c, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, c)
		defer c.Close()
	}
	for i, c := range conns {
		var fk int
		var jm string
		var bt int
		if err := c.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&fk); err != nil {
			t.Fatal(err)
		}
		if err := c.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&jm); err != nil {
			t.Fatal(err)
		}
		if err := c.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&bt); err != nil {
			t.Fatal(err)
		}
		if fk != 1 || jm != "wal" || bt != 5000 {
			t.Errorf("conn %d: foreign_keys=%d journal_mode=%s busy_timeout=%d", i, fk, jm, bt)
		}
	}
}

const endless = `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n) SELECT COUNT(*) FROM n WHERE i < 0`

// A statement ends with its context even if the context ends just before the statement runs, when the single
// interrupt of the driver does nothing.
func TestInterruptIsNeverLost(t *testing.T) {
	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE a(n)`); err != nil {
		t.Fatal(err)
	}
	run := map[string]func(ctx context.Context) error{
		"exec":  func(ctx context.Context) error { _, err := db.ExecContext(ctx, `INSERT INTO a `+endless); return err },
		"query": func(ctx context.Context) error { var n int; return db.QueryRowContext(ctx, endless).Scan(&n) },
	}
	for name, f := range run {
		for i := 0; i < 300; i++ {
			ctx, cancel := context.WithCancel(context.Background())
			time.AfterFunc(time.Duration(i)*time.Microsecond, cancel)
			ended := make(chan error, 1)
			go func() { ended <- f(ctx) }()
			select {
			case err := <-ended:
				if err == nil {
					t.Fatalf("%s: no error", name)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("%s, ended after %d µs: goes on", name, i)
			}
			cancel()
		}
		if _, err := db.Exec(`INSERT INTO a VALUES (1)`); err != nil { // the next statement is not hit
			t.Fatal(err)
		}
	}
}
