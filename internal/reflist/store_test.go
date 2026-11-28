package reflist

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

// build imports src and opens the result.
func build(t *testing.T, src io.Reader) (*List, Origin) {
	t.Helper()
	part := filepath.Join(t.TempDir(), PartName)
	o, err := Build(context.Background(), src, part, Origin{Source: "test.csv", TimeMs: 1234}, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	l, err := Open(part)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return l, o
}

func buildFile(t *testing.T, name string) (*List, Origin) {
	t.Helper()
	f, err := os.Open(testdata + name)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	return build(t, f)
}

func entries(t *testing.T, l *List) []Entry {
	t.Helper()
	rows, err := l.db.Query(`SELECT ` + entryColumns + ` FROM list ORDER BY hex`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var all []Entry
	for rows.Next() {
		e, err := scanEntry(rows)
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, e)
	}
	return all
}

// The table of testdata/reflist/README.md.
func TestBuildMergesDuplicates(t *testing.T) {
	l, o := buildFile(t, "duplicates.csv")
	want := []Entry{
		{Hex: "f00401", Registration: "XX-EAA", TypeCode: "A320", TypeDesc: "Airbus A320", Operator: "Example Air", Year: 2015, Military: true, Interesting: true},
		{Hex: "f00402", Registration: "XX-EAB", TypeCode: "C172", TypeDesc: "Cessna 172"},
		{Hex: "f00403", Registration: "XX-EAC", TypeCode: "PC12", TypeDesc: "Pilatus PC-12", Operator: "Sample Airways", Year: 2018},
		{Hex: "f00404", Registration: "XX-EAD", TypeCode: "DH8D", Operator: "First Operator"},
		{Hex: "f00405", Registration: "XX-EAE", TypeCode: "E190"},
	}
	if got := entries(t, l); !reflect.DeepEqual(got, want) {
		t.Errorf("entries:\n got %+v\nwant %+v", got, want)
	}
	wantOrigin := Origin{Source: "test.csv", TimeMs: 1234, Counts: Counts{11, 10, 1}, Entries: 5}
	if o != wantOrigin || l.Origin() != wantOrigin {
		t.Errorf("origin: built %+v, stored %+v", o, l.Origin())
	}
	if e, ok := l.Lookup("f00404"); !ok || !reflect.DeepEqual(e, want[3]) {
		t.Errorf("Lookup: %+v %v", e, ok)
	}
	if _, ok := l.Lookup("f0ffff"); ok {
		t.Error("Lookup of an unknown hex")
	}
}

func TestBuildFlagYesWins(t *testing.T) {
	l, _ := build(t, strings.NewReader("f00001;XX-A;;0000\nf00001;XX-A;;1010\nf00001;XX-A;;0100\nf00001;XX-A;;0001\n"))
	e, _ := l.Lookup("f00001")
	if !e.Military || !e.Interesting || !e.PIA || !e.LADD {
		t.Errorf("flags: %+v", e)
	}
}

func export(t *testing.T, l *List) []byte {
	t.Helper()
	var out bytes.Buffer
	if err := l.Export(&out); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func TestExportRoundTrip(t *testing.T) {
	for _, file := range []string{"tar1090.csv.gz", "opensky.csv", "plane-alert.csv", "bom-semicolon.csv", "duplicates.csv", "broken-some.csv"} {
		first, _ := buildFile(t, file)
		data := export(t, first)
		second, o := build(t, bytes.NewReader(data))
		a, b := entries(t, first), entries(t, second)
		if !reflect.DeepEqual(a, b) || o.Skipped != 0 || o.Accepted != len(a) {
			t.Errorf("%s: %+v\n first %+v\nsecond %+v", file, o, a, b)
		}
	}
	l, _ := buildFile(t, "tar1090.csv")
	z, err := gzip.NewReader(bytes.NewReader(export(t, l)))
	if err != nil {
		t.Fatal(err)
	}
	text, _ := io.ReadAll(z)
	want := "hex;registration;type_code;type_desc;operator;year;military;interesting;pia;ladd\n" +
		"f00001;XX-AAA;A20N;AIRBUS A-320neo;Example Air;2019;0;0;0;0\n"
	if !strings.HasPrefix(string(text), want) {
		t.Errorf("export begins:\n%.200s", text)
	}
}

func TestBuildFailureRemovesPart(t *testing.T) {
	dir := t.TempDir()
	part := filepath.Join(dir, PartName)
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	many := strings.Repeat("f00001;XX-A\n", 2*blockRows)
	during, stop := context.WithCancel(context.Background())
	for name, run := range map[string]func() error{
		"mostly invalid": func() error {
			_, err := Build(context.Background(), strings.NewReader("f00001;XX-A\nx\ny\n"), part, Origin{}, 0, nil)
			return err
		},
		"cancelled before": func() error {
			_, err := Build(cancelled, strings.NewReader(many), part, Origin{}, 0, nil)
			return err
		},
		"cancelled in a pause": func() error {
			_, err := Build(during, strings.NewReader(many), part, Origin{}, time.Hour, func(int64) { stop() })
			return err
		},
	} {
		if err := run(); err == nil {
			t.Errorf("%s: no error", name)
		}
		if left, _ := os.ReadDir(dir); len(left) != 0 {
			t.Errorf("%s: left %v", name, left)
		}
	}
}

func TestBuildReplacesOldPartAndReportsProgress(t *testing.T) {
	part := filepath.Join(t.TempDir(), "odd ?#% name.part")
	os.WriteFile(part, []byte("left over"), 0o600)
	src := strings.Repeat("f00001;XX-A\n", 2*blockRows+1)
	var steps []int64
	_, err := Build(context.Background(), strings.NewReader(src), part, Origin{}, time.Millisecond,
		func(n int64) { steps = append(steps, n) })
	if err != nil {
		t.Fatal(err)
	}
	if len(steps) != 3 || steps[2] != int64(len(src)) {
		t.Errorf("progress: %v of %d", steps, len(src))
	}
	if fi, err := os.Stat(part); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("file: %v %v", fi, err)
	}
	l, err := Open(part)
	if err != nil {
		t.Fatal(err)
	}
	l.Close()
}

func TestOpenErrors(t *testing.T) {
	dir := t.TempDir()
	if _, err := Open(filepath.Join(dir, FileName)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing: %v", err)
	}
	for name, content := range map[string]string{"empty": "", "text": strings.Repeat("no database ", 100)} {
		p := filepath.Join(dir, name)
		os.WriteFile(p, []byte(content), 0o600)
		if _, err := Open(p); key(err) != "err.reflist.damaged" {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestCleanParts(t *testing.T) {
	dir := t.TempDir()
	keep := []string{FileName, "adsbwatch-20261128-0000.zip.part"}
	for _, n := range append([]string{PartName, PartName + "-journal", DownloadPartName}, keep...) {
		os.WriteFile(filepath.Join(dir, n), []byte("x"), 0o600)
	}
	if err := CleanParts(dir); err != nil {
		t.Fatal(err)
	}
	var left []string
	files, _ := os.ReadDir(dir)
	for _, f := range files {
		left = append(left, f.Name())
	}
	if !reflect.DeepEqual(left, []string{"adsbwatch-20261128-0000.zip.part", FileName}) {
		t.Errorf("left: %v", left)
	}
	if err := CleanParts(filepath.Join(dir, "none")); err != nil {
		t.Errorf("missing folder: %v", err)
	}
}

// TestBuildLarge imports a list of the size of a real one and watches the memory:
// the list must never be held in memory as a whole.
func TestBuildLarge(t *testing.T) {
	if testing.Short() {
		t.Skip("short")
	}
	const lines = 650000
	r, w := io.Pipe()
	go func() {
		b := bufio.NewWriter(w)
		for i := 0; i < lines; i++ {
			// an odd factor gives every line another hex, in no particular order
			hex := (uint32(i) * 2654435761) & 0xffffff
			fmt.Fprintf(b, "%06x;XX-%06d;A320;00;AIRBUS A-320 example;2010;Example Air %d\n", hex, i, i%5000)
		}
		b.Flush()
		w.Close()
	}()
	runtime.GC()
	var m runtime.MemStats
	var peak uint64
	blocks := 0
	sample := func(int64) {
		blocks++
		runtime.ReadMemStats(&m)
		if m.HeapAlloc > peak {
			peak = m.HeapAlloc
		}
	}
	part := filepath.Join(t.TempDir(), PartName)
	start := time.Now()
	o, err := Build(context.Background(), r, part, Origin{}, 0, sample)
	if err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(part)
	t.Logf("%d entries in %v, %d blocks, heap peak %.1f MB, file %.1f MB",
		o.Entries, time.Since(start).Round(100*time.Millisecond), blocks, float64(peak)/(1<<20), float64(fi.Size())/(1<<20))
	if o.Entries != lines || peak > 40<<20 {
		t.Errorf("entries %d, heap peak %d bytes", o.Entries, peak)
	}
}
