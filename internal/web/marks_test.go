package web

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"adsbwatch/internal/i18n"
	"adsbwatch/internal/store"
)

type fakeMarks struct {
	ms   []store.Mark
	next int64
}

func (f *fakeMarks) Marks(from, to time.Time) (out []store.Mark, err error) {
	for _, m := range f.ms {
		if m.TS >= from.Unix() && m.TS < to.Unix() {
			out = append(out, m)
		}
	}
	return
}

func (f *fakeMarks) SaveMark(id int64, at time.Time, text string) (bool, error) {
	if id == 0 {
		f.next++
		f.ms = append(f.ms, store.Mark{ID: f.next, TS: at.Unix(), Kind: store.MarkUser, Text: text})
		return true, nil
	}
	for i := range f.ms {
		if f.ms[i].ID == id && f.ms[i].Kind == store.MarkUser {
			f.ms[i].TS, f.ms[i].Text = at.Unix(), text
			return true, nil
		}
	}
	return false, nil
}

func (f *fakeMarks) DeleteMark(id int64) error {
	for i := range f.ms {
		if f.ms[i].ID == id {
			f.ms = append(f.ms[:i], f.ms[i+1:]...)
			break
		}
	}
	return nil
}

func TestMarksAPI(t *testing.T) {
	s := cfgServer(t)
	now := time.Date(2026, 12, 31, 12, 30, 20, 0, time.UTC)
	s.Now = func() time.Time { return now }
	f := &fakeMarks{next: 10}
	s.Marks = f
	if w := put(s, `{"timezone":"Europe/Berlin","language":"de"}`, "application/json"); w.Code != 200 {
		t.Fatal(w.Body)
	}
	post := func(body string) (int, string) {
		w := authPost(s, "/api/marks", body, nil)
		return w.Code, w.Body.String()
	}
	list := func(q string) (out []markDTO) {
		w := get(s.Handler(), "/api/marks?"+q, "127.0.0.1:1")
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(w.Code, w.Body, err)
		}
		return
	}
	mark := func(date, clock, text string) string {
		b, _ := json.Marshal(map[string]string{"date": date, "time": clock, "text": text})
		return string(b)
	}
	// Now, in the time zone of the settings (13:30 in Berlin), and at any time before.
	for _, c := range []struct {
		body string
		code int
	}{
		{mark("2026-12-31", "13:30", " Antenne getauscht "), 200},
		{mark("2026-12-31", "13:31", "x"), 422},
		{mark("2027-01-01", "00:00", "x"), 422},
		{mark("2026-07-01", "08:00", strings.Repeat("ä", 60)), 200},
		{mark("2026-07-01", "08:00", strings.Repeat("ä", 61)), 422},
		{mark("1969-07-20", "21:17", "x"), 422}, // no period would show it
		{mark("2026-07-01", "08:00", "  "), 422},
		{mark("2026-07-01", "08:00", "a\nb"), 422},
		{mark("2026-02-30", "08:00", "x"), 422},
		{mark("2026-07-01", "", "x"), 422},
		{`{"id":99,"date":"2026-07-01","time":"08:00","text":"x"}`, 404},
		{`{"id":"1"}`, 400},
	} {
		if code, body := post(c.body); code != c.code {
			t.Errorf("%s: %d %s, want %d", c.body, code, body, c.code)
		}
	}
	f.ms = append(f.ms, store.Mark{ID: 5, TS: now.Unix() - 60, Kind: store.MarkGain, Text: i18n.PackKey("mark.gain", "gain", "40.2")})
	got := list("range=24h")
	if len(got) != 2 || got[0].Text != "Antenne getauscht" || got[0].Date != "2026-12-31" || got[0].Time != "13:30" || !got[0].Own ||
		got[1].Text != "Verstärkung 40.2 dB" || got[1].Own {
		t.Fatalf("%+v", got)
	}
	if n := len(list("range=max")); n != 3 {
		t.Errorf("max: %d marks, want 3", n)
	}
	if n := len(list("from=2026-07-01&to=2026-07-01")); n != 1 {
		t.Errorf("1 July: %d marks", n)
	}
	id := strconv.FormatInt(got[0].ID, 10)
	if code, body := post(`{"id":` + id + `,"date":"2026-12-31","time":"08:15","text":"neu"}`); code != 200 {
		t.Fatal(code, body)
	}
	if code, _ := post(`{"id":5,"date":"2026-12-31","time":"08:15","text":"neu"}`); code != 404 {
		t.Errorf("a mark of the service was changed: %d", code)
	}
	if code, _ := post(`{"id":5,"delete":true}`); code != 200 {
		t.Error("a mark of the service cannot be deleted")
	}
	if got = list("range=24h"); len(got) != 1 || got[0].Text != "neu" || got[0].Time != "08:15" {
		t.Fatalf("%+v", got)
	}
	// With a password: reading is open, changing is not.
	if w := authPost(s, "/api/auth/password", `{"password":"secret1"}`, nil); w.Code != 200 {
		t.Fatal(w.Body)
	}
	if code, _ := post(`{"id":` + id + `,"delete":true}`); code != 401 {
		t.Errorf("locked: %d", code)
	}
	if len(list("range=24h")) != 1 {
		t.Error("locked: reading does not work")
	}
}
