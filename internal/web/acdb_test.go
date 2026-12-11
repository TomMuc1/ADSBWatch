package web

import (
	"encoding/json"
	"strings"
	"testing"

	"adsbwatch/internal/acdb"
)

func TestAircraftDTOHasDatabaseFields(t *testing.T) {
	s := newServer()
	s.Lookup = func(hex string) acdb.Info {
		if hex == "3c6444" {
			return acdb.Info{TypeCode: "A320", ICAODesc: "L2J", WTC: "M", Country: "DE", Operator: "Example Air"}
		}
		return acdb.Info{}
	}
	w := get(s.Handler(), "/api/aircraft", "127.0.0.1:1")
	var list []AircraftDTO
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	for _, a := range list {
		if a.Hex == "3c6444" && (a.Type != "A320" || a.ICAODesc != "L2J" || a.WTC != "M" || a.Country != "DE" || a.Operator != "Example Air") {
			t.Errorf("%+v", a)
		}
		if a.Hex == "aaaaaa" && (a.Type != "" || a.Country != "" || a.Operator != "") {
			t.Errorf("%+v", a)
		}
	}
}

func TestACDBEndpoints(t *testing.T) {
	s := cfgServer(t)
	if w := get(s.Handler(), "/api/acdb", "127.0.0.1:1"); w.Code != 404 {
		t.Errorf("without database: %d", w.Code)
	}
	s.ACStats = func() acdb.Stats { return acdb.Stats{Total: 5, Unknown: 2, OK: true} }
	w := get(s.Handler(), "/api/acdb", "127.0.0.1:1")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"total":5`) {
		t.Errorf("%d %s", w.Code, w.Body)
	}
}
