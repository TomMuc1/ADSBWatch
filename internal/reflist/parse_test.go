package reflist

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"reflect"
	"strings"
	"testing"

	"adsbwatch/internal/einsatz"
	"adsbwatch/internal/i18n"
)

const testdata = "../../testdata/reflist/"

// parseFile returns all accepted rows, with the year limit fixed for stable results.
func parseFile(t *testing.T, name string) ([]Row, Counts, error) {
	t.Helper()
	f, err := os.Open(testdata + name)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var rows []Row
	n, err := parse(f, func(r Row) error { rows = append(rows, r); return nil }, MaxBytes, 2026)
	return rows, n, err
}

func key(err error) string {
	var e *i18n.Error
	if errors.As(err, &e) {
		return e.Key
	}
	if err != nil {
		return err.Error()
	}
	return ""
}

// The numbers are those of testdata/reflist/README.md.
func TestParseFiles(t *testing.T) {
	for _, c := range []struct {
		file    string
		want    Counts
		entries int
	}{
		{"tar1090.csv", Counts{15, 14, 1}, 14},
		{"tar1090.csv.gz", Counts{15, 14, 1}, 14},
		{"opensky.csv", Counts{10, 8, 2}, 8},
		{"opensky_2025.csv", Counts{6, 5, 1}, 5},
		{"plane_alert.csv", Counts{9, 8, 1}, 8},
		{"bom_semicolon.csv", Counts{9, 9, 0}, 9},
		{"duplicates.csv", Counts{11, 10, 1}, 5},
		{"broken_some.csv", Counts{20, 13, 7}, 13},
	} {
		rows, n, err := parseFile(t, c.file)
		hexes := map[string]bool{}
		for _, r := range rows {
			hexes[r.Hex] = true
		}
		if err != nil || n != c.want || len(rows) != n.Accepted || len(hexes) != c.entries {
			t.Errorf("%s: %+v, %d rows, %d entries, error %v; want %+v, %d entries",
				c.file, n, len(rows), len(hexes), err, c.want, c.entries)
		}
	}
}

func TestParseAborts(t *testing.T) {
	for file, want := range map[string]string{
		"broken_most.csv": "err.reflist.mostly_invalid",
		"no_hex.csv":      "err.reflist.no_hex",
		"not_csv.png":     "err.reflist.no_hex",
		"adsbx.json":      "err.reflist.no_hex",
	} {
		if _, _, err := parseFile(t, file); key(err) != want {
			t.Errorf("%s: %v, want %s", file, err, want)
		}
	}
	if _, n, _ := parseFile(t, "broken_most.csv"); n != (Counts{10, 4, 6}) {
		t.Errorf("broken_most.csv: %+v", n)
	}
}

func TestParseValues(t *testing.T) {
	flags := func(r Row) [4]bool { return [4]bool{r.Military, r.Interesting, r.PIA, r.LADD} }
	byHex := func(file string) map[string]Row {
		rows, _, err := parseFile(t, file)
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]Row{}
		for _, r := range rows {
			if _, ok := m[r.Hex]; !ok {
				m[r.Hex] = r
			}
		}
		return m
	}
	check := func(m map[string]Row, want ...Row) {
		for _, w := range want {
			if got := m[w.Hex]; !reflect.DeepEqual(got, w) {
				t.Errorf("%s:\n got %+v\nwant %+v", w.Hex, got, w)
			}
		}
	}

	m := byHex("tar1090.csv")
	check(m,
		Row{Hex: "f00002", Registration: "XX-AAB", TypeCode: "B738", TypeDesc: "BOEING 737-800", Operator: "Sample Airways", Year: 2012},
		Row{Hex: "f0000b", TypeCode: "A333"},
		Row{Hex: "f0000d", Registration: "XX-AAM"})
	for hex, want := range map[string][4]bool{
		"f00003": {true, false, false, false}, "f00004": {false, true, false, false},
		"f00005": {false, false, true, false}, "f00006": {false, false, false, true},
		"f00007": {true, true, false, false}, "f00008": {true, false, false, false},
		"f00009": {},
	} {
		if got := flags(m[hex]); got != want {
			t.Errorf("tar1090 flags %s: %v, want %v", hex, got, want)
		}
	}
	if got := m["f0000f"].Operator; got != "Example; Charter" {
		t.Errorf("quoted operator: %q", got)
	}

	m = byHex("opensky.csv")
	check(m,
		Row{Hex: "f00101", Registration: "XX-BAA", TypeCode: "A320", TypeDesc: "A320 214", Operator: "Example Air", Year: 2009},
		Row{Hex: "f00102", Registration: "XX-BAB", TypeCode: "B738", TypeDesc: "737-8AS, Winglets", Operator: "Sample Leasing, Ltd.", Year: 2012},
		Row{Hex: "f00103", Registration: "XX-BAC", TypeCode: "C172", TypeDesc: `172S "Skyhawk"`, Operator: `Demo "Flying" Club`},
		Row{Hex: "f00106", TypeCode: "E190", TypeDesc: "ERJ 190-100"})
	if got := m["f00108"].Operator; got != "Test Owner" {
		t.Errorf("owner fallback: %q", got)
	}

	m = byHex("opensky_2025.csv")
	check(m,
		Row{Hex: "f00601", Registration: "XX-FAA", TypeCode: "A320", TypeDesc: "Airbus A320-214", Operator: "Example Air", Year: 2011},
		Row{Hex: "f00602", Registration: "XX-FAB", TypeCode: "B77W", TypeDesc: "777-300(ER)", Operator: "Sample Leasing, Llc"},
		Row{Hex: "f00603", Registration: "XX-FAC", TypeCode: "RV7", TypeDesc: "Van's RV-7", Operator: "Women's Flying Club"},
		Row{Hex: "f00604", Registration: "XX-FAD", TypeCode: "ULAC", TypeDesc: `"Pro`},
		Row{Hex: "f00606", TypeCode: "E190"})

	m = byHex("plane_alert.csv")
	check(m, Row{Hex: "f00202", Registration: "XX-CAB", TypeCode: "P8", Operator: "Demo Navy", Military: true})
	for hex, want := range map[string][4]bool{
		"f00201": {true, false, false, false}, "f00204": {false, true, true, false},
		"f00205": {false, true, false, true}, "f00206": {true, false, false, false},
		"f00207": {false, true, false, true}, "f00209": {},
	} {
		if got := flags(m[hex]); got != want {
			t.Errorf("plane-alert flags %s: %v, want %v", hex, got, want)
		}
	}

	m = byHex("bom_semicolon.csv")
	check(m,
		Row{Hex: "f00301", Registration: "XX-DAA", TypeCode: "A320", TypeDesc: "Airbus A320", Operator: "Example Air", Year: 2010, Military: true},
		Row{Hex: "f00305", Registration: "XX-DAE", TypeCode: "C25A", TypeDesc: "Cessna Citation", Operator: "Test Holding", Year: 2005})
	if m["f00306"].Operator != `Demo "Quoted" Air` || m["f00307"].TypeDesc != "Embraer; 175" ||
		m["f00308"].Operator != "Flugdienst Müller & Söhne" {
		t.Errorf("quotes/umlauts: %+v %+v %+v", m["f00306"], m["f00307"], m["f00308"])
	}
	for hex, r := range m {
		want := hex == "f00301" || hex == "f00303" || hex == "f00307" || hex == "f00309"
		if r.Military != want {
			t.Errorf("bom military %s: %v", hex, r.Military)
		}
	}

	m = byHex("broken_some.csv")
	check(m,
		Row{Hex: "f00509", Registration: "XX-FAI", TypeDesc: "bad type code", Operator: "Example Air", Year: 2010},
		Row{Hex: "f0050a", TypeCode: "B738", TypeDesc: "bad registration", Operator: "Example Air", Year: 2010},
		Row{Hex: "f0050e", Registration: "XX-FAN", TypeCode: "B738", TypeDesc: "tab here", Operator: "Example Air", Year: 1900},
		Row{Hex: "f00510", Registration: "XX-FAP"},
		Row{Hex: "f00511", Registration: "XX-FAQ", TypeDesc: "type too short"})
	for _, hex := range []string{"f0050b", "f0050c", "f0050d"} {
		if m[hex].Year != 0 {
			t.Errorf("%s: year %d", hex, m[hex].Year)
		}
	}
	long := strings.TrimSpace(strings.Repeat("Example Long Operator Name ", 3))
	if got := m["f0050f"].Operator; got != long || len(got) != 80 {
		t.Errorf("long operator: %q", got)
	}
}

func TestNormalise(t *testing.T) {
	for _, c := range []struct{ got, want string }{
		{cleanRegistration("d-aiab "), "D-AIAB"},
		{cleanRegistration("D AIAB"), ""},
		{cleanRegistration("54+01"), "54+01"},
		{cleanTypeCode("a20n"), "A20N"},
		{cleanTypeCode("A380X"), ""},
		{cleanHex(" ABCDEF "), "abcdef"},
		{cleanHex("~abcde"), ""},
		{cleanYear("1899", 2026), ""},
		{cleanYear("1900", 2026), "1900"},
		{cleanYear("2026", 2026), "2026"},
		{cleanYear("2027", 2026), ""},
		{cleanYear("2009-05-01", 2026), "2009"},
		{cleanYear("2009-02-30", 2026), ""},
		{cleanYear("+999", 2026), ""},
		{cleanText("  a \u00a0 \x00 b\r\n\xff"), "a b"},
		{cleanText(strings.Repeat("ü", 90)), strings.Repeat("ü", 80)},
		{cleanText(strings.Repeat("a", 79) + " bc"), strings.Repeat("a", 79)},
	} {
		if c.got != c.want {
			t.Errorf("got %q, want %q", c.got, c.want)
		}
	}
}

func parseString(s string, limit int64) (Counts, error) {
	return parse(strings.NewReader(s), func(Row) error { return nil }, limit, 2026)
}

func TestParseLimits(t *testing.T) {
	line := "f00001;XX-AAA\n"
	big := strings.Repeat(line, 20000) // 280 kB
	if _, err := parseString(big, 1<<20); err != nil {
		t.Errorf("below the limit: %v", err)
	}
	if _, err := parseString(big, 100<<10); key(err) != "err.reflist.too_large" {
		t.Errorf("plain over the limit: %v", err)
	}
	var packed bytes.Buffer
	z := gzip.NewWriter(&packed)
	io.WriteString(z, big)
	z.Close()
	if _, err := parseString(packed.String(), 100<<10); key(err) != "err.reflist.too_large" {
		t.Errorf("gzip over the limit: %v", err)
	}
	if _, err := parseString(packed.String()[:packed.Len()/2], MaxBytes); key(err) != "err.reflist.gzip" {
		t.Errorf("truncated gzip: %v", err)
	}
	if _, err := parseString("\x1f\x8bgarbage", MaxBytes); key(err) != "err.reflist.gzip" {
		t.Errorf("broken gzip header: %v", err)
	}
	open := line + "f00002;\"never closed\n" + strings.Repeat(line, 200000)
	if _, err := parseString(open, MaxBytes); key(err) != "err.reflist.record" {
		t.Errorf("unterminated quote: %v", err)
	}
}

func TestParseAbortBorders(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"", "err.reflist.no_hex"},
		{"icao,reg\n", "err.reflist.no_rows"},
		{"icao,reg\nf00001,\n", "err.reflist.no_rows"},
		{"f00001;XX-A\nbad;XX-B\n", ""}, // exactly half is accepted
		{"f00001;XX-A\nbad;XX-B\nbad;XX-C\n", "err.reflist.mostly_invalid"},
		{"\n\nicao,reg\n\nf00001,XX-A\n", ""},
	} {
		if _, err := parseString(c.in, MaxBytes); key(err) != c.want {
			t.Errorf("%q: %v, want %q", c.in, err, c.want)
		}
	}
	stop := errors.New("stop")
	_, err := Parse(strings.NewReader("f00001;XX-A\n"), func(Row) error { return stop })
	if err != stop {
		t.Errorf("error of fn: %v", err)
	}
}

// German military aircraft are recognised by their registration.
func TestMilitaryRegistration(t *testing.T) {
	var reg string
	if _, err := parse(strings.NewReader("f00001;54+01\n"), func(r Row) error { reg = r.Registration; return nil }, 1000, 2026); err != nil {
		t.Fatal(err)
	}
	if code, _ := einsatz.Classify(einsatz.Input{Registration: reg}); code != einsatz.Mil {
		t.Errorf("registration %q: %q", reg, code)
	}
}
