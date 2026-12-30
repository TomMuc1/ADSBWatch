package acdb

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// What is known is not written any more once the next start replaces the file.
func TestDiscard(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	l := New(func() string { return path }, func() string { return "" }, time.Hour)
	if err := l.Load(); err != nil {
		t.Fatal(err)
	}
	l.Offer("f00001", Info{Registration: "ZZ-OLD"})
	if err := l.Flush(time.Now()); err != nil {
		t.Fatal(err)
	}
	l.Offer("f00002", Info{Registration: "ZZ-NEW"})
	l.Discard()
	l.Offer("f00003", Info{Registration: "ZZ-NEW"})
	if err := l.Close(time.Now()); err != nil {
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

// A damaged file is reported, tried again before the next regular write, and nothing is lost when it works again.
func TestUnusableFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	if err := os.WriteFile(path, []byte(strings.Repeat("no database ", 1000)), 0o600); err != nil {
		t.Fatal(err)
	}
	l := New(func() string { return path }, nil, time.Hour)
	now := time.Now()
	if err := l.Load(); err == nil || l.Unusable() == nil || l.Stats().FileError == "" {
		t.Fatalf("%v, %+v", err, l.Stats())
	}
	l.Offer("f00001", Info{TypeCode: "A320"})
	if err := l.Tick(now); err == nil {
		t.Error("written into a damaged file")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if l.Tick(now.Add(reopenAfter / 2)); l.Unusable() == nil {
		t.Error("tried again at once")
	}
	if err := l.Tick(now.Add(reopenAfter)); err != nil || l.Unusable() != nil || l.Stats().FileError != "" {
		t.Errorf("%v, %v", err, l.Unusable())
	}
	if err := l.Close(now); err != nil {
		t.Fatal(err)
	}
	if n := len(dump(t, path, oldColumns)); n != 1 {
		t.Errorf("%d rows", n)
	}
}
