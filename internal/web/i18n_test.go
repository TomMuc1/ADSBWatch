package web

import (
	"encoding/json"
	"testing"

	"adsbwatch/internal/config"
)

func TestI18nAPI(t *testing.T) {
	s := newServer()
	cs, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	c := cs.Get()
	c.Language = "de"
	if err := cs.Update(c); err != nil {
		t.Fatal(err)
	}
	s.Config = cs
	h := s.Handler()
	for query, want := range map[string][3]string{
		"":         {"de", "de-DE", "Suche"},
		"?lang=es": {"es", "es-ES", "Búsqueda"},
		"?lang=xx": {"de", "de-DE", "Suche"},
	} {
		w := get(h, "/api/i18n"+query, "127.0.0.1:1")
		var got struct {
			Lang, Locale string
			Units        string
			Texts        map[string]string
		}
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatalf("%q: %v", query, err)
		}
		if got.Lang != want[0] || got.Locale != want[1] || got.Texts["nav.search"] != want[2] {
			t.Errorf("%q: %s %s %q", query, got.Lang, got.Locale, got.Texts["nav.search"])
		}
		if got.Units != "metric" {
			t.Errorf("%q: units %q", query, got.Units)
		}
		if w.Header().Get("Cache-Control") != "no-store" {
			t.Error("Cache-Control missing")
		}
	}
}

func TestI18nAPIUnits(t *testing.T) {
	s := newServer()
	cs, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	c := cs.Get()
	c.Units = "aviation"
	if err := cs.Update(c); err != nil {
		t.Fatal(err)
	}
	s.Config = cs
	h := s.Handler()
	for query, want := range map[string]string{"": "aviation", "?units=imperial": "imperial", "?units=xx": "aviation"} {
		var got struct{ Units string }
		if err := json.Unmarshal(get(h, "/api/i18n"+query, "127.0.0.1:1").Body.Bytes(), &got); err != nil {
			t.Fatalf("%q: %v", query, err)
		}
		if got.Units != want {
			t.Errorf("%q: %q, want %q", query, got.Units, want)
		}
	}
}
