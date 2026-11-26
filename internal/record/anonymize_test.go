package record

import (
	"bytes"
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"
)

func TestAnonymize(t *testing.T) {
	body := func(now, messages, lat string) json.RawMessage {
		return json.RawMessage(`{"now":` + now + `,"messages":` + messages + `,"aircraft":[` +
			`{"hex":"aaaaaa","lat":` + lat + `,"lon":20.0,"nav_qnh":1013.2,"mlat":[],"tisb":["lat"],"lastPosition":{"lat":10.0,"lon":20.0}},` +
			`{"hex":"bbbbbb","flight":"DLH4AB  ","lat":12.0,"lon":22.0},{"hex":"~cccccc","flight":"DEABC","alt_baro":"ground"}]}`)
	}
	es := []Entry{
		{T: 1000000, Body: body("999.5", "500", "10.0")},
		{T: 1001000, Body: body("1000.5", "600", "10.0")},
		{T: 1700000, Body: body("1700.5", "900", "10.0")}, // beyond Duration
	}
	var buf bytes.Buffer
	n, err := Anonymize(es, &buf, AnonymizeOptions{Duration: 10 * time.Minute, CenterLat: 50, CenterLon: 8})
	if err != nil || n != 2 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	for _, leak := range []string{"lastPosition", "nav_qnh", `"mlat"`, "aaaaaa", "bbbbbb", "cccccc", "DLH", "DEABC"} {
		if strings.Contains(buf.String(), leak) {
			t.Errorf("%s not dropped", leak)
		}
	}
	out, err := Read(&buf)
	if err != nil || len(out) != 2 {
		t.Fatalf("read back: %d, %v", len(out), err)
	}
	if out[0].T != AnonymizeStart.UnixMilli() || out[1].T-out[0].T != 1000 {
		t.Errorf("times %d %d", out[0].T, out[1].T)
	}
	var d anonDoc
	if err := json.Unmarshal(out[1].Body, &d); err != nil {
		t.Fatal(err)
	}
	if d.Messages != 100 || math.Abs(d.Now-(float64(AnonymizeStart.Unix())+0.5)) > 0.01 {
		t.Errorf("now %v messages %d", d.Now, d.Messages)
	}
	// mean position was 11/21: both aircraft move by +39/-13 and keep their spacing
	lat1, lon1, ok1 := position(d.Aircraft[0])
	lat2, lon2, ok2 := position(d.Aircraft[1])
	if !ok1 || !ok2 || lat1 != 49 || lon1 != 7 || lat2 != 51 || lon2 != 9 {
		t.Errorf("positions %v/%v %v/%v", lat1, lon1, lat2, lon2)
	}
	if string(d.Aircraft[0]["hex"]) != `"f00001"` || string(d.Aircraft[1]["hex"]) != `"f00002"` ||
		string(d.Aircraft[2]["hex"]) != `"~f00003"` || string(d.Aircraft[1]["flight"]) != `"ZAA101  "` ||
		string(d.Aircraft[2]["flight"]) != `"ZZ002"` {
		t.Errorf("identities %s %s %s / %s %s", d.Aircraft[0]["hex"], d.Aircraft[1]["hex"], d.Aircraft[2]["hex"],
			d.Aircraft[1]["flight"], d.Aircraft[2]["flight"])
	}
	if len(d.Aircraft) != 3 || string(d.Aircraft[0]["tisb"]) != `["lat"]` || string(d.Aircraft[2]["alt_baro"]) != `"ground"` {
		t.Errorf("aircraft %v", d.Aircraft)
	}

	buf.Reset()
	if _, err := Anonymize(es, &buf, AnonymizeOptions{CenterLat: 50, CenterLon: 8, RadiusKm: 100}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "f00002") || !strings.Contains(buf.String(), "~f00001") {
		t.Error("radius must drop distant positions and keep aircraft without position")
	}
}

func TestAnonymizeNeedsPositions(t *testing.T) {
	es := []Entry{{T: 1, Body: json.RawMessage(`{"now":1,"aircraft":[{"hex":"a"}]}`)}}
	if _, err := Anonymize(es, &bytes.Buffer{}, AnonymizeOptions{}); err == nil {
		t.Error("expected an error")
	}
}
