package acdb

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"

	"adsbwatch/internal/reflist"
)

// RefFunc returns the aircraft list entry for a lower-case hex address.
type RefFunc func(hex string) (reflist.Entry, bool)

// refBlock is how many aircraft ReapplyReference looks up before it takes the lock.
const refBlock = 500

// listField is one value an aircraft list can fill. Shared fields may also come from the
// receiver, which then wins; the others only ever come from the list.
type listField struct {
	name   string
	shared bool
	get    func(*Info) string
	set    func(*Info, string)
	from   func(reflist.Entry) string
}

func flagText(f Flag) string {
	switch f {
	case FlagYes:
		return "1"
	case FlagNo:
		return "0"
	}
	return ""
}

func flagOf(s string) Flag {
	switch s {
	case "1":
		return FlagYes
	case "0":
		return FlagNo
	}
	return FlagUnknown
}

func boolText(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

func strField(name string, p func(*Info) *string, from func(reflist.Entry) string) listField {
	return listField{name: name, shared: true,
		get: func(in *Info) string { return *p(in) }, set: func(in *Info, v string) { *p(in) = v }, from: from}
}

func flagField(name string, p func(*Info) *Flag, from func(reflist.Entry) bool) listField {
	return listField{name: name,
		get:  func(in *Info) string { return flagText(*p(in)) },
		set:  func(in *Info, v string) { *p(in) = flagOf(v) },
		from: func(e reflist.Entry) string { return boolText(from(e)) }}
}

// listFields in the order they appear in ref_fields.
var listFields = []listField{
	strField("registration", func(in *Info) *string { return &in.Registration }, func(e reflist.Entry) string { return e.Registration }),
	strField("type_code", func(in *Info) *string { return &in.TypeCode }, func(e reflist.Entry) string { return e.TypeCode }),
	strField("type_desc", func(in *Info) *string { return &in.TypeDesc }, func(e reflist.Entry) string { return e.TypeDesc }),
	strField("operator", func(in *Info) *string { return &in.Operator }, func(e reflist.Entry) string { return e.Operator }),
	{name: "year",
		get: func(in *Info) string {
			if in.Year == 0 {
				return ""
			}
			return strconv.Itoa(in.Year)
		},
		set: func(in *Info, v string) { in.Year, _ = strconv.Atoi(v) },
		from: func(e reflist.Entry) string {
			if e.Year == 0 {
				return ""
			}
			return strconv.Itoa(e.Year)
		}},
	flagField("military", func(in *Info) *Flag { return &in.Military }, func(e reflist.Entry) bool { return e.Military }),
	flagField("interesting", func(in *Info) *Flag { return &in.Interesting }, func(e reflist.Entry) bool { return e.Interesting }),
	flagField("pia", func(in *Info) *Flag { return &in.PIA }, func(e reflist.Entry) bool { return e.PIA }),
	flagField("ladd", func(in *Info) *Flag { return &in.LADD }, func(e reflist.Entry) bool { return e.LADD }),
}

func hasRef(refFields, name string) bool {
	if name == "" {
		return false
	}
	for _, f := range strings.Split(refFields, ",") {
		if f == name {
			return true
		}
	}
	return false
}

// withRef returns refFields with name added or removed, in the order of listFields.
func withRef(refFields, name string, on bool) string {
	var out []string
	for _, f := range listFields {
		if f.name == name && on || f.name != name && hasRef(refFields, f.name) {
			out = append(out, f.name)
		}
	}
	return strings.Join(out, ",")
}

// MissionFlags is the PiAware flags value with the list's military and interesting flags
// added, in PiAware notation: first character military, second interesting. "2" says that only
// the list knows it (einsatz.Input).
func (in Info) MissionFlags() string {
	b := []byte(in.Flags)
	set := func(i int) {
		for len(b) <= i {
			b = append(b, '0')
		}
		if b[i] != '1' {
			b[i] = '2'
		}
	}
	if in.Military == FlagYes {
		set(0)
	}
	if in.Interesting == FlagYes {
		set(1)
	}
	return string(b)
}

// SetReference sets the aircraft list (nil = none). It takes effect for aircraft seen for
// the first time from now on; ReapplyReference brings the known ones in line.
func (l *Lookup) SetReference(ref RefFunc) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ref = ref
	l.refGen++
}

// fillFromList (mu held) applies a list entry (have = false: not in the list) to r.
// Fields the list filled before are set again, also to empty; empty fields are filled;
// fields with a receiver value stay. Reports whether anything changed.
func (l *Lookup) fillFromList(r *rec, e reflist.Entry, have bool) bool {
	changed := false
	for _, f := range listFields {
		cur, inRef := f.get(&r.Info), hasRef(r.RefFields, f.name)
		if !inRef && cur != "" {
			continue // the receiver's value
		}
		v := ""
		if have {
			v = f.from(e)
		}
		if v != cur {
			f.set(&r.Info, v)
			changed = true
		}
		if inRef != (v != "") {
			r.RefFields = withRef(r.RefFields, f.name, v != "")
			changed = true
		}
	}
	if changed {
		r.dirty = true
	}
	return changed
}

// checkRef (mu held) applies the list to r once per run.
func (l *Lookup) checkRef(r *rec) {
	if r.refChecked || l.ref == nil {
		return
	}
	r.refChecked = true
	e, ok := l.ref(r.Hex)
	l.fillFromList(r, e, ok)
}

// mergeReceiver (mu held) keeps list values where the receiver result e has nothing and
// lets non-empty receiver values take over list fields. prev is the entry before.
// Reports whether a field that held a receiver value became empty.
func mergeReceiver(e *Info, prev Info) (lost bool) {
	e.keepListValues(prev)
	for _, f := range listFields {
		if !f.shared {
			continue
		}
		switch {
		case !hasRef(prev.RefFields, f.name):
			lost = lost || f.get(&prev) != "" && f.get(e) == ""
		case f.get(e) == "":
			f.set(e, f.get(&prev))
		default:
			e.RefFields = withRef(e.RefFields, f.name, false)
		}
	}
	return lost
}

// ReapplyReference brings every known aircraft in line with the current list (after an
// import) or empties the list fields (after SetReference(nil)). Lookups run outside the
// lock, refBlock at a time. Stops early if the list changes meanwhile (another call
// follows then) or ctx ends. Returns the number of changed aircraft.
func (l *Lookup) ReapplyReference(ctx context.Context) int {
	l.mu.Lock()
	ref, gen := l.ref, l.refGen
	hexes := make([]string, 0, len(l.cache))
	for h := range l.cache {
		hexes = append(hexes, h)
	}
	l.mu.Unlock()
	type found struct {
		e  reflist.Entry
		ok bool
	}
	changed := 0
	for i := 0; i < len(hexes) && ctx.Err() == nil; i += refBlock {
		block := hexes[i:]
		if len(block) > refBlock {
			block = block[:refBlock]
		}
		res := make([]found, len(block))
		if ref != nil {
			for j, h := range block {
				res[j].e, res[j].ok = ref(h)
			}
		}
		l.mu.Lock()
		if l.refGen != gen {
			l.mu.Unlock()
			return changed
		}
		for j, h := range block {
			if r := l.cache[h]; r != nil {
				r.refChecked = true
				if l.fillFromList(r, res[j].e, res[j].ok) {
					changed++
				}
			}
		}
		l.mu.Unlock()
	}
	return changed
}

// metaList is the key of the list in meta.
const metaList = "list"

// Applied returns which list (reflist.State.ID, "" = none) the stored aircraft were last brought in line with
// completely. ok is false if the file is not open.
func (l *Lookup) Applied() (id string, ok bool) {
	l.io.Lock()
	defer l.io.Unlock()
	if l.db == nil {
		return "", false
	}
	err := l.db.QueryRow(`SELECT value FROM meta WHERE key = ?`, metaList).Scan(&id)
	return id, err == nil || errors.Is(err, sql.ErrNoRows)
}

// SetApplied notes that list id is applied and written. Until then the next start does it again.
func (l *Lookup) SetApplied(id string) error {
	l.io.Lock()
	defer l.io.Unlock()
	if l.db == nil {
		return nil
	}
	_, err := l.db.Exec(`INSERT INTO meta(key, value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, metaList, id)
	return err
}
