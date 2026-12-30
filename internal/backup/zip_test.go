package backup

import (
	"archive/zip"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"adsbwatch/internal/acdb"
)

// fileOf returns a copy function that makes a file of size bytes, all zeros and without taking room.
func fileOf(size int64) func(context.Context, string) error {
	return func(_ context.Context, dst string) error {
		f, err := os.Create(dst)
		if err != nil {
			return err
		}
		defer f.Close()
		return f.Truncate(size)
	}
}

// The large databases are only stored in the ZIP, the rest is deflated.
func TestBundleMethods(t *testing.T) {
	dir := t.TempDir()
	b, err := Prepare(context.Background(), Source{Dir: dir, Overflights: fileOf(5000), Metrics: fileOf(4000), Aircraft: fileOf(3000),
		Settings: func() ([]byte, error) { return []byte(strings.Repeat(" ", 2000)), nil }})
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "b.zip")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Write(f, time.Now()); err != nil {
		t.Fatal(err)
	}
	f.Close()
	b.Close()
	zr, err := zip.OpenReader(p)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	want := map[string]uint64{DBName: 5000, MetricsName: 4000, acdb.FileName: 3000, ConfigName: 2000}
	for _, e := range zr.File {
		stored := e.Name == DBName || e.Name == MetricsName
		if e.UncompressedSize64 != want[e.Name] || (e.Method == zip.Store) != stored || (e.CompressedSize64 == want[e.Name]) != stored {
			t.Errorf("%s: method %d, %d of %d bytes", e.Name, e.Method, e.CompressedSize64, e.UncompressedSize64)
		}
	}
	if len(zr.File) != len(want) {
		t.Errorf("%d entries", len(zr.File))
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Errorf("left: %v", left)
	}
}

// Copies are only made with room for them; the error names the numbers.
func TestPrepareNeedsRoom(t *testing.T) {
	copied := false
	free := uint64(SpareBytes + 500<<20 - 1)
	src := Source{Dir: t.TempDir(), Size: func() uint64 { return 500 << 20 }, Free: func(string) (uint64, error) { return free, nil },
		Overflights: func(_ context.Context, dst string) error { copied = true; return fileOf(1)(nil, dst) }}
	if _, err := Prepare(context.Background(), src); err == nil || copied || !strings.Contains(err.Error(), "1524 MB needed, 1523 MB free") {
		t.Errorf("copied %v, %v", copied, err)
	}
	free++
	b, err := Prepare(context.Background(), src)
	if err != nil || !copied {
		t.Fatal(err)
	}
	b.Close()
	src.Free = func(string) (uint64, error) { return 0, errors.New("gone") }
	if _, err := Prepare(context.Background(), src); err == nil {
		t.Error("unknown free space")
	}
}

// A backup beyond the 4 GB of a plain ZIP, which this and other programs must read. It takes 9 GB of disk and
// some seconds: ADSB_BIGZIP=<folder>, where it leaves big.zip for unzip -t.
func TestBigBackup(t *testing.T) {
	dir := os.Getenv("ADSB_BIGZIP")
	if dir == "" {
		t.Skip("ADSB_BIGZIP not set")
	}
	const size = 4<<30 + 100<<20
	b, err := Prepare(context.Background(), Source{Dir: dir, Overflights: fileOf(size), Metrics: fileOf(2<<30 + 5)})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	p := filepath.Join(dir, "big.zip")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Write(f, time.Now()); err != nil {
		t.Fatal(err)
	}
	f.Close()
	zr, err := zip.OpenReader(p)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	entries, total, err := entriesOf(&zr.Reader)
	if err != nil || total != size+2<<30+5 {
		t.Fatalf("%d bytes, %v", total, err)
	}
	for _, e := range entries {
		dst := filepath.Join(dir, "unpacked")
		if err := extract(context.Background(), e, dst); err != nil {
			t.Fatalf("%s: %v", e.Name, err)
		}
		if fi, err := os.Stat(dst); err != nil || uint64(fi.Size()) != e.UncompressedSize64 {
			t.Errorf("%s: %v %v", e.Name, fi, err)
		}
		os.Remove(dst)
	}
}
