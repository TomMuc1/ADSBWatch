package acdb

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"adsbwatch/internal/swap"
)

func TestReplace(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, FileName)
	l := New(func() string { return path }, func() string { return "" }, time.Hour)
	if err := l.Load(); err != nil {
		t.Fatal(err)
	}
	defer l.Close(time.Now())
	l.Offer("f00009", Info{Registration: "ZZ-OLD"})
	if err := l.Flush(time.Now()); err != nil {
		t.Fatal(err)
	}

	// a broken file changes nothing
	bad := filepath.Join(dir, "bad.restore.tmp")
	os.WriteFile(bad, []byte(strings.Repeat("not a database ", 100)), 0o600)
	if _, err := l.Replace(time.Now(), bad); err == nil {
		t.Fatal("broken file accepted")
	}
	if l.Peek("f00009").Registration != "ZZ-OLD" || l.Stats().Total != 1 {
		t.Errorf("after refused replace: %+v", l.Stats())
	}
	if _, err := os.Stat(bad); err != nil {
		t.Errorf("source gone: %v", err)
	}

	// an older version is migrated
	src := filepath.Join(dir, "v1.restore.tmp")
	writeV1(t, src)
	old, err := l.Replace(time.Now(), src)
	if err != nil {
		t.Fatal(err)
	}
	if l.Peek("f00009").Registration != "" || l.Peek("f00001").Registration != "XX-AAA" || l.Stats().Total != 3 {
		t.Errorf("after replace: %+v", l.Stats())
	}
	if got := dump(t, path, `PRAGMA user_version`); got[0] != "2" {
		t.Errorf("version %v", got)
	}

	// and can be taken back
	newer, err := l.Replace(time.Now(), old)
	if err != nil {
		t.Fatal(err)
	}
	swap.Remove(newer)
	if l.Peek("f00009").Registration != "ZZ-OLD" || l.Stats().Total != 1 {
		t.Errorf("taken back: %+v", l.Stats())
	}

	// clear
	if _, err := l.Replace(time.Now(), ""); err != nil {
		t.Fatal(err)
	}
	if l.Stats().Total != 0 || len(dump(t, path, oldColumns)) != 0 {
		t.Errorf("not empty: %+v", l.Stats())
	}
	l.Offer("f00002", Info{Registration: "ZZ-NEW"})
	if err := l.Flush(time.Now()); err != nil {
		t.Fatal(err)
	}
	if n := len(dump(t, path, oldColumns)); n != 1 {
		t.Errorf("%d rows", n)
	}
}

func TestInspect(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "good.db")
	writeV1(t, good)
	if err := Inspect(good); err != nil {
		t.Errorf("older version: %v", err)
	}
	write := func(name string, queries ...string) string {
		p := filepath.Join(dir, name)
		db, err := sql.Open("sqlite", "file:"+p)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		for _, q := range queries {
			if _, err := db.Exec(q); err != nil {
				t.Fatal(err)
			}
		}
		return p
	}
	text := filepath.Join(dir, "text.db")
	os.WriteFile(text, []byte(strings.Repeat("hello ", 100)), 0o600)
	for _, p := range []string{
		write("newer.db", migrations[0], `PRAGMA user_version = 99`),
		write("foreign.db", `CREATE TABLE x(a)`),
		write("othertables.db", `CREATE TABLE x(a)`, `PRAGMA user_version = 1`),
		text,
		filepath.Join(dir, "missing.db"),
	} {
		if err := Inspect(p); err == nil {
			t.Errorf("%s accepted", filepath.Base(p))
		}
	}
	if got := dump(t, good, `PRAGMA user_version`); got[0] != "1" {
		t.Errorf("inspect changed the file: %v", got)
	}
}
