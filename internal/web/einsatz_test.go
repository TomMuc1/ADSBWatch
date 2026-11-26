package web

import (
	"encoding/json"
	"strings"
	"testing"

	"adsbwatch/internal/acdb"
)

func TestAircraftDTOHasEinsatz(t *testing.T) {
	s := newServer()
	s.Lookup = func(hex string) acdb.Info {
		if hex == "3c6444" {
			return acdb.Info{Operator: "Bundespolizei"}
		}
		return acdb.Info{}
	}
	w := get(s.Handler(), "/api/aircraft", "127.0.0.1:1")
	var list []AircraftDTO
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, a := range list {
		if a.Hex == "3c6444" {
			found = true
			if a.Einsatz != "gov" || !strings.Contains(a.EinsatzGrund, "operator") {
				t.Errorf("%+v", a)
			}
		} else if a.Einsatz != "" {
			t.Errorf("unexpected mission: %+v", a)
		}
	}
	if !found {
		t.Fatal("3c6444 missing")
	}
}

func TestPassesEinsatzFilterAndCSV(t *testing.T) {
	s := passServer(t)
	db, _ := s.DB()
	db.SQL.Exec(`UPDATE passes SET einsatz='mil?', einsatz_grund='hexblock:DE' WHERE hex='4d21a2'`)
	db.SQL.Exec(`UPDATE passes SET einsatz='gov', einsatz_grund='callsign:CHX' WHERE hex='abc123'`)
	var r struct {
		Total  int `json:"total"`
		Passes []struct {
			Hex, Einsatz, EinsatzGrund string
		} `json:"passes"`
	}
	for q, want := range map[string]int{"": 3, "any": 2, "mil": 1, "gov": 1} {
		if c := getJSON(t, s, "/api/passes?einsatz="+q, &r); c != 200 || r.Total != want {
			t.Errorf("einsatz=%q: %d total %d, want %d", q, c, r.Total, want)
		}
	}
	if w := get(s.Handler(), "/api/passes?einsatz=xyz", "127.0.0.1:1"); w.Code != 400 {
		t.Errorf("bad filter: %d", w.Code)
	}
	if w := get(s.Handler(), "/api/passes?sort=einsatz", "127.0.0.1:1"); w.Code != 200 {
		t.Errorf("sort: %d", w.Code)
	}
	w := get(s.Handler(), "/api/passes?format=csv&order=asc", "127.0.0.1:1")
	lines := strings.Split(strings.TrimSpace(w.Body.String()), "\n")
	if !strings.HasSuffix(lines[0], ",mission,mission_reason") || !strings.HasSuffix(lines[2], ",mil?,hexblock:DE") ||
		!strings.HasSuffix(lines[1], ",,") {
		t.Errorf("csv: %q", lines)
	}
}
