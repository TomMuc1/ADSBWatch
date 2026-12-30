// Package reflist handles the aircraft list a user loads to fill in missing aircraft
// data. This file is the funnel (SPEC 3a): it accepts CSV, plain or gzip, with or
// without a header line, and yields cleaned rows one at a time.
package reflist

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/csv"
	"errors"
	"io"
	"strconv"
	"strings"
	"time"
	"unicode"

	"adsbwatch/internal/i18n"
)

const (
	// MaxBytes limits the unpacked list (and the raw download or upload).
	MaxBytes = 200 << 20
	// maxRecord stops an unterminated quote or a binary file from pulling the
	// whole input into memory as one record.
	maxRecord  = 1 << 20
	maxTextLen = 80
	minYear    = 1900
)

// Row is one cleaned line of a list. Zero values mean "not known" (flags: no).
type Row struct {
	Hex          string // six lower-case hex digits
	Registration string
	TypeCode     string
	TypeDesc     string
	Operator     string
	Year         int
	Military     bool
	Interesting  bool
	PIA          bool
	LADD         bool
}

// Counts says what happened to the data lines (header and empty lines not counted).
type Counts struct {
	Read     int `json:"read"`
	Accepted int `json:"accepted"`
	Skipped  int `json:"skipped"`
}

// columns holds, per field, the indexes of the matching columns in order of preference.
type columns struct {
	hex, reg, typ, desc, op, year []int
	mil, interesting, pia, ladd   []int
	flags                         []int // tar1090 bit string
}

// tar1090Columns is the order of a file without header: HEX;REG;TYPE;FLAGS;DESC;YEAR;OWNOP.
func tar1090Columns() columns {
	return columns{hex: []int{0}, reg: []int{1}, typ: []int{2}, flags: []int{3},
		desc: []int{4}, year: []int{5}, op: []int{6}}
}

// headerColumns maps a header line; ok is false if it has no hex column, which means
// the line is not a header.
func headerColumns(rec []string) (c columns, ok bool) {
	byName := map[string][]int{}
	for i, name := range rec {
		n := strings.ToLower(strings.Join(strings.Fields(name), ""))
		n = strings.TrimLeft(n, "$#")
		byName[n] = append(byName[n], i)
	}
	pick := func(names ...string) []int {
		var idx []int
		for _, n := range names {
			idx = append(idx, byName[n]...)
		}
		return idx
	}
	c = columns{
		hex:         pick("icao", "icao24", "hex", "icaohex"),
		reg:         pick("reg", "registration", "regid"),
		desc:        pick("desc", "description", "model", "type_desc"),
		op:          pick("ownop", "operator", "owner"),
		year:        pick("year", "built"),
		mil:         pick("military", "mil"),
		interesting: pick("interesting"),
		pia:         pick("pia"),
		ladd:        pick("ladd"),
		flags:       pick("flags"),
	}
	// For the type only the best name counts: plane-alert has a long text in "Type"
	// next to the code in "ICAO Type".
	for _, n := range []string{"icaotype", "typecode", "type_code", "type"} {
		if c.typ = byName[n]; c.typ != nil {
			break
		}
	}
	return c, len(c.hex) > 0
}

// first returns the first value that is not empty after cleaning.
func first(rec []string, idx []int, clean func(string) string) string {
	for _, i := range idx {
		if i < len(rec) {
			if v := clean(rec[i]); v != "" {
				return v
			}
		}
	}
	return ""
}

func (c columns) row(rec []string, maxYear int) Row {
	r := Row{
		Hex:          first(rec, c.hex, cleanHex),
		Registration: first(rec, c.reg, cleanRegistration),
		TypeCode:     first(rec, c.typ, cleanTypeCode),
		TypeDesc:     first(rec, c.desc, cleanText),
		Operator:     first(rec, c.op, cleanText),
	}
	r.Year, _ = strconv.Atoi(first(rec, c.year, func(s string) string { return cleanYear(s, maxYear) }))
	bits := first(rec, c.flags, cleanBits)
	bit := func(i int) bool { return i < len(bits) && bits[i] == '1' }
	yes := func(idx []int) bool { return first(rec, idx, cleanYes) != "" }
	r.Military = bit(0) || yes(c.mil)
	r.Interesting = bit(1) || yes(c.interesting)
	r.PIA = bit(2) || yes(c.pia)
	r.LADD = bit(3) || yes(c.ladd)
	return r
}

func (r Row) valid() bool { return r.Hex != "" && (r.Registration != "" || r.TypeCode != "") }

// only reports whether s is not empty and consists of the allowed characters.
func only(s, allowed string) bool {
	return s != "" && strings.Trim(s, allowed) == ""
}

const (
	digits    = "0123456789"
	upperCase = "ABCDEFGHIJKLMNOPQRSTUVWXYZ"
)

func cleanHex(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if len(s) != 6 || !only(s, digits+"abcdef") {
		return ""
	}
	return s
}

func cleanRegistration(s string) string {
	s = strings.ToUpper(strings.TrimSpace(s))
	if !only(s, upperCase+digits+"-+") {
		return ""
	}
	return s
}

func cleanTypeCode(s string) string {
	s = strings.ToUpper(strings.TrimSpace(s))
	if len(s) < 2 || len(s) > 4 || !only(s, upperCase+digits) {
		return ""
	}
	return s
}

// cleanText collapses white space, drops control characters and invalid UTF-8 and
// limits the length.
func cleanText(s string) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' '
		case unicode.IsControl(r) || r == unicode.ReplacementChar:
			return -1
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > maxTextLen {
		s = strings.TrimSpace(string(r[:maxTextLen]))
	}
	return s
}

// cleanYear accepts a year or a date YYYY-MM-DD and returns the year.
func cleanYear(s string, maxYear int) string {
	s = strings.TrimSpace(s)
	if len(s) == len("2006-01-02") {
		if _, err := time.Parse("2006-01-02", s); err != nil {
			return ""
		}
		s = s[:4]
	}
	if len(s) != 4 || !only(s, digits) {
		return ""
	}
	if y, _ := strconv.Atoi(s); y < minYear || y > maxYear {
		return ""
	}
	return s
}

func cleanBits(s string) string {
	s = strings.TrimSpace(s)
	if !only(s, "01") {
		return ""
	}
	return s
}

// cleanYes returns "1" for yes and "" for everything else.
func cleanYes(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "yes", "y", "1", "true":
		return "1"
	}
	return ""
}

// delimiter picks the more frequent of ';' and ',' outside quotes in the first line.
func delimiter(line []byte) rune {
	semi, comma, quoted := 0, 0, false
	for _, b := range line {
		switch {
		case b == '"':
			quoted = !quoted
		case quoted:
		case b == ';':
			semi++
		case b == ',':
			comma++
		}
	}
	if semi > comma {
		return ';'
	}
	return ','
}

// swapQuote exchanges ' and ", leaving every other character alone.
func swapQuote(r rune) rune {
	switch r {
	case '\'':
		return '"'
	case '"':
		return '\''
	}
	return r
}

// swapQuotes applies swapQuote to a byte stream (both are ASCII, so UTF-8 stays intact).
type swapQuotes struct{ r io.Reader }

func (s swapQuotes) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	for i, b := range p[:n] {
		if b == '\'' || b == '"' {
			p[i] = byte(swapQuote(rune(b)))
		}
	}
	return n, err
}

var (
	errTooLarge  = errors.New("input too large")
	errLongEntry = errors.New("record too long")
)

// guard enforces the size limit and the limit per record.
type guard struct {
	r           io.Reader
	total       int64 // bytes still allowed in all
	sinceRecord int   // bytes read since the last complete record
}

func (g *guard) Read(p []byte) (int, error) {
	if g.sinceRecord > maxRecord {
		return 0, errLongEntry
	}
	n, err := g.r.Read(p)
	g.sinceRecord += n
	if g.total -= int64(n); g.total < 0 {
		return 0, errTooLarge
	}
	return n, err
}

// Parse reads a list and calls fn for every valid line, duplicates included. An error
// from fn stops the run and is returned. Whether more than half of the lines are
// invalid is only known at the end, so the caller must discard what fn received if
// Parse returns an error.
func Parse(r io.Reader, fn func(Row) error) (Counts, error) {
	return parse(r, fn, MaxBytes, time.Now().Year())
}

func parse(r io.Reader, fn func(Row) error, limit int64, maxYear int) (Counts, error) {
	var n Counts
	in := bufio.NewReader(r)
	packed := false
	if magic, _ := in.Peek(2); len(magic) == 2 && magic[0] == 0x1f && magic[1] == 0x8b {
		z, err := gzip.NewReader(in)
		if err != nil {
			return n, i18n.E("err.reflist.gzip", "error", err.Error())
		}
		defer z.Close()
		packed, r = true, z
	} else {
		r = in
	}
	fail := func(err error) error {
		switch {
		case errors.Is(err, errTooLarge):
			return i18n.E("err.reflist.too_large", "mb", limit>>20)
		case errors.Is(err, errLongEntry):
			return i18n.E("err.reflist.record")
		case packed:
			return i18n.E("err.reflist.gzip", "error", err.Error())
		}
		return err
	}

	g := &guard{r: r, total: limit}
	text := bufio.NewReaderSize(g, 64<<10)
	if bom, _ := text.Peek(3); bytes.Equal(bom, []byte("\xef\xbb\xbf")) {
		text.Discard(3)
	}
	head, err := text.Peek(text.Size())
	if err != nil && err != io.EOF {
		return n, fail(err)
	}
	if i := bytes.IndexByte(head, '\n'); i >= 0 {
		head = head[:i]
	}

	// OpenSky's current export quotes with ' (doubled inside a value). encoding/csv only
	// knows ", so swap the two characters on the way in and back in every value.
	single := len(head) > 0 && head[0] == '\''
	var src io.Reader = text
	if single {
		src = swapQuotes{text}
		head = bytes.Map(swapQuote, head)
	}
	cr := csv.NewReader(src)
	cr.Comma = delimiter(head)
	cr.LazyQuotes = true
	cr.FieldsPerRecord = -1
	cr.ReuseRecord = true

	cols := tar1090Columns()
	header, anyHex, start := false, false, true
	for {
		rec, err := cr.Read()
		g.sinceRecord = 0
		if err == io.EOF {
			break
		}
		if err != nil {
			return n, fail(err)
		}
		if len(rec) == 1 && strings.TrimSpace(rec[0]) == "" {
			continue
		}
		if single {
			for i, v := range rec {
				if strings.ContainsAny(v, `'"`) {
					rec[i] = strings.Map(swapQuote, v)
				}
			}
		}
		if start {
			start = false
			if c, ok := headerColumns(rec); ok {
				cols, header = c, true
				continue
			}
		}
		n.Read++
		row := cols.row(rec, maxYear)
		anyHex = anyHex || row.Hex != ""
		if !row.valid() {
			n.Skipped++
			continue
		}
		n.Accepted++
		if err := fn(row); err != nil {
			return n, err
		}
	}

	switch {
	case !header && !anyHex:
		// also the case for a header without a hex column, JSON and binary files
		return n, i18n.E("err.reflist.no_hex")
	case n.Accepted == 0:
		return n, i18n.E("err.reflist.no_rows")
	case 2*n.Skipped > n.Read:
		return n, i18n.E("err.reflist.mostly_invalid", "skipped", n.Skipped, "read", n.Read)
	}
	return n, nil
}
