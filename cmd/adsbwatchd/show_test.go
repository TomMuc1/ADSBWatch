package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"adsbwatch/internal/adsb"
)

func TestPrintSnapshot(t *testing.T) {
	s, _ := adsb.Parse([]byte(`{"messages":5,"aircraft":[
	 {"hex":"3c6444","flight":"DLH1 ","alt_baro":35000,"gs":450,"track":90,"lat":50.1,"lon":8.6,"seen":0.5},
	 {"hex":"aaaaaa","alt_baro":"ground","seen":2},
	 {"hex":"bbbbbb","seen":3,"mlat":["lat"]}]}`))
	var b bytes.Buffer
	printSnapshot(&b, s, 2, time.Unix(1700000000, 0))
	out := b.String()
	for _, want := range []string{"3 aircraft (1 with position)", "DLH1", "35000", "833 (450)", "ground", "… and 1 more"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}
