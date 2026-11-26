package web

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"adsbwatch/internal/acdb"
)

func TestAircraftDTOHasDatabaseFields(t *testing.T) {
	s := newServer()
	s.Lookup = func(hex string) acdb.Info {
		if hex == "3c6444" {
			return acdb.Info{TypeCode: "A320", ICAODesc: "L2J", WTC: "M", Country: "DE"}
		}
		return acdb.Info{}
	}
	w := get(s.Handler(), "/api/aircraft", "127.0.0.1:1")
	var list []AircraftDTO
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	for _, a := range list {
		if a.Hex == "3c6444" && (a.Type != "A320" || a.ICAODesc != "L2J" || a.WTC != "M" || a.Country != "DE") {
			t.Errorf("%+v", a)
		}
		if a.Hex == "aaaaaa" && (a.Type != "" || a.Country != "") {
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
	s.ACBackup = func() (string, int64, error) { return "/x/aircraft-1.zip", 99, nil }
	w := get(s.Handler(), "/api/acdb", "127.0.0.1:1")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"total":5`) {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	if w := postBody(s, "/api/acdb/backup", `{}`); w.Code != 200 || !strings.Contains(w.Body.String(), `"file":"aircraft-1.zip"`) {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	r := httptest.NewRequest("POST", "/api/acdb/backup", strings.NewReader("{}"))
	r.RemoteAddr = "127.0.0.1:1"
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, r) // no JSON content type: CSRF protection
	if rec.Code == 200 {
		t.Error("must require application/json")
	}
}
