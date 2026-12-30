package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

// bg is for tests that end nothing.
var bg = context.Background()

func onDB(d *DB) search { return search{d, bg} }

// The browser has gone: nothing goes on for it.
func TestSearchEndsWithItsRequest(t *testing.T) {
	d := statDB(t)
	for i := 0; i < 3*ExportBlock; i++ {
		if _, err := d.SQL.Exec(`INSERT INTO passes(hex, callsign, type_code, first_ts) VALUES ('abc123', 'EXA1', 'A320', ?)`, t0.UnixMilli()+int64(i)*1000); err != nil {
			t.Fatal(err)
		}
	}
	for name, f := range map[string]PassFilter{"all": {}, "type": {Type: "a32"}, "several": {Type: "a32", Callsign: "exa", Hex: "abc"}} {
		ctx, cancel := context.WithCancel(bg)
		blocks := 0
		err := d.ExportPasses(ctx, f, true, func([]Pass) error { blocks++; cancel(); return nil })
		if err == nil || blocks != 1 {
			t.Errorf("%s: %d blocks, %v", name, blocks, err)
		}
		if _, err := d.ListPasses(ctx, f, PassPaging{PerPage: PerPage}); err == nil {
			t.Errorf("%s: the search went on", name)
		}
	}
	ctx, cancel := context.WithCancel(bg)
	cancel()
	if _, err := d.Stats(ctx, t0, time.UTC, RangeMax, "metric"); err == nil {
		t.Error("the statistics went on")
	}
	// An error of the receiving side ends an export, too.
	gone, blocks := errors.New("gone"), 0
	if err := d.ExportPasses(bg, PassFilter{}, true, func([]Pass) error { blocks++; return gone }); err != gone || blocks != 1 {
		t.Errorf("%d blocks, %v", blocks, err)
	}
}

// SQLite stops in the middle of a query.
func TestQueryIsInterrupted(t *testing.T) {
	d := statDB(t)
	ctx, cancel := context.WithTimeout(bg, 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	var n int
	err := search{d, ctx}.queryRow(`WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x < 1000000000) SELECT COUNT(*) FROM c`).Scan(&n)
	if took := time.Since(start); err == nil || took > 2*time.Second {
		t.Errorf("%v after %v", err, took)
	}
}
