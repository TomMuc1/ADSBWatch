package web

import (
	"strings"
	"testing"

	"adsbwatch/internal/acdb"
)

func TestSelectionCount(t *testing.T) {
	s := cfgServer(t)
	s.Tracker = newServer().Tracker
	s.Lookup = func(hex string) acdb.Info {
		if hex == "3c6444" {
			return acdb.Info{TypeCode: "EC35", ICAODesc: "H2T", Operator: "Bundespolizei", Registration: "D-HDSI"}
		}
		return acdb.Info{}
	}
	total := float64(len(s.Tracker.All()))
	if total < 2 {
		t.Fatalf("%v aircraft", total)
	}
	for body, want := range map[string]float64{
		`{}`: total, `{"only":[]}`: total, `{"only":["ec35"]}`: 1, `{"only":["DHDSI","3C6444"]}`: 1, `{"only":["NOPE"]}`: 0,
		`{"only":["NOPE"],"only_gov":true}`: 1, `{"only_heli":true}`: 1, `{"only_mil":true}`: 0,
	} {
		w := postBody(s, "/api/selection/count", body)
		if m := decode(t, w); w.Code != 200 || m["matches"] != want || m["total"] != total {
			t.Errorf("%s: %d %s, want %v", body, w.Code, w.Body, want)
		}
	}
	if w := postBody(s, "/api/selection/count?lang=de", `{"only":["DLH*","a_b"]}`); w.Code != 422 || !strings.Contains(w.Body.String(), "a_b") {
		t.Errorf("invalid entry: %d %s", w.Code, w.Body)
	}
	if w := postBody(s, "/api/selection/count", `{"only":5}`); w.Code != 400 {
		t.Errorf("wrong type: %d", w.Code)
	}
	if w := send(s, "POST", "/api/selection/count", "text/plain", `{}`, nil); w.Code != 415 {
		t.Errorf("text/plain: %d", w.Code)
	}
	if w := get(s.Handler(), "/api/selection/count", "127.0.0.1:1"); w.Code != 405 {
		t.Errorf("GET: %d", w.Code)
	}
}

// The selection is saved and read through /api/config; a single field keeps the others.
func TestSelectionInConfig(t *testing.T) {
	s := cfgServer(t)
	if w := put(s, `{"zone":{"only":["DLH*","54+01"],"only_heli":true}}`, "application/json"); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if w := put(s, `{"zone":{"radius_km":7}}`, "application/json"); w.Code != 200 || !strings.Contains(w.Body.String(), `"only":["DLH*","54+01"],"only_mil":false,"only_gov":false,"only_heli":true`) {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	if w := put(s, `{"zone":{"only":["*"]}}`, "application/json"); w.Code != 422 {
		t.Errorf("%d %s", w.Code, w.Body)
	}
}
