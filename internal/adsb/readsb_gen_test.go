package adsb_test

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"sort"
	"testing"

	"adsbwatch/internal/record"
)

// Regenerate with: go test ./internal/adsb -run TestGenReadsb -update
var update = flag.Bool("update", false, "rewrite testdata/sample-readsb.ndjson")

const (
	samplePath       = "../../testdata/sample.ndjson"
	readsbSamplePath = "../../testdata/sample-readsb.ndjson"
	militaryHex      = "f00003" // gets dbFlags 1
	interestingHex   = "f00006" // gets dbFlags 2
	staleAfter_s     = 30.0     // older positions move to lastPosition
)

func readEntries(t *testing.T, path string) []record.Entry {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	es, err := record.Read(f)
	if err != nil {
		t.Fatal(err)
	}
	return es
}

type object = map[string]json.RawMessage

func raw(t *testing.T, v interface{}) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// genReadsb turns the dump1090-fa sample into readsb-style data. Every added
// value is invented; the format follows readsb's README-json.md.
func genReadsb(t *testing.T) []byte {
	es := readEntries(t, samplePath)
	docs := make([]object, len(es))
	lists := make([][]object, len(es))
	all := map[string]bool{}
	for i, e := range es {
		if err := json.Unmarshal(e.Body, &docs[i]); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(docs[i]["aircraft"], &lists[i]); err != nil {
			t.Fatal(err)
		}
		for _, a := range lists[i] {
			all[hexOf(a)] = true
		}
	}
	hexes := make([]string, 0, len(all))
	for h := range all {
		hexes = append(hexes, h)
	}
	sort.Strings(hexes)
	index := map[string]int{}
	for i, h := range hexes {
		index[h] = i
	}
	types := [][2]string{{"A320", "AIRBUS A-320"}, {"B738", "BOEING 737-800"},
		{"EC35", "EUROCOPTER EC-135"}, {"C172", "CESSNA 172 Skyhawk"}}

	var out bytes.Buffer
	for i, e := range es {
		for _, a := range lists[i] {
			h := hexOf(a)
			n := index[h]
			a["type"] = raw(t, "adsb_icao")
			// about every second aircraft is "in the database"
			if n%2 == 0 || h == militaryHex || h == interestingHex {
				typ := types[(n/2)%len(types)]
				reg := fmt.Sprintf("ZZ-%c%c%c", 'A'+n/676%26, 'A'+n/26%26, 'A'+n%26)
				a["r"] = raw(t, reg)
				a["t"] = raw(t, typ[0])
				a["desc"] = raw(t, typ[1])
				a["ownOp"] = raw(t, "Example Air")
			}
			switch h {
			case militaryHex:
				a["dbFlags"] = raw(t, 1)
			case interestingHex:
				a["dbFlags"] = raw(t, 2)
			}
			var seenPos float64
			_ = json.Unmarshal(a["seen_pos"], &seenPos)
			switch {
			case a["lat"] == nil:
				a["rr_lat"] = raw(t, 50.0+float64(n%11-5)/10)
				a["rr_lon"] = raw(t, 8.0+float64(n%13-6)/10)
			case seenPos > staleAfter_s:
				last := object{"lat": a["lat"], "lon": a["lon"], "seen_pos": a["seen_pos"]}
				a["lastPosition"] = raw(t, last)
				delete(a, "lat")
				delete(a, "lon")
				delete(a, "seen_pos")
			}
		}
		docs[i]["aircraft"] = raw(t, lists[i])
		line := raw(t, record.Entry{T: e.T, Body: raw(t, docs[i])})
		out.Write(line)
		out.WriteByte('\n')
	}
	return out.Bytes()
}

func hexOf(a object) string {
	var s string
	_ = json.Unmarshal(a["hex"], &s)
	return s
}

// TestGenReadsb keeps the committed readsb sample in step with the generator.
func TestGenReadsb(t *testing.T) {
	want := genReadsb(t)
	if *update {
		if err := os.WriteFile(readsbSamplePath, want, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	got, err := os.ReadFile(readsbSamplePath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("%s is outdated, run: go test ./internal/adsb -run TestGenReadsb -update", readsbSamplePath)
	}
}
