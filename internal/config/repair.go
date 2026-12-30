package config

// Invalid settings do not stop the service (SPEC 4): Open reads config.json value by
// value and replaces what is wrong in memory only.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"adsbwatch/internal/i18n"
)

// lenient reads config.json into fd, so that a value of the wrong type leaves only itself
// at its default.
type lenient struct {
	fd       *fileData
	problems []error
	seen     map[string]bool
	mailOff  bool // where or how mails are sent is unreadable
}

// decodeLenient fails only if b is not a JSON object.
func decodeLenient(b []byte, fd *fileData) ([]error, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(b, &top); err != nil {
		return nil, err
	}
	l := &lenient{fd: fd, seen: map[string]bool{}}
	for _, k := range sortedKeys(top) {
		l.walk([]string{k}, top[k])
	}
	if l.mailOff {
		fd.Mail.Send = false
	}
	return l.problems, nil
}

func sortedKeys(m map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// walk goes down to the single values. Alarm rules and the lists of texts are read
// entry by entry.
func (l *lenient) walk(path []string, raw json.RawMessage) {
	name := strings.ToLower(strings.Join(path, "."))
	isArray := bytes.HasPrefix(bytes.TrimSpace(raw), []byte("["))
	switch {
	case name == "alarm.rules" && isArray:
		l.rules(raw)
		return
	case (name == "mail.recipients" || name == "reflist.urls" || name == "zone.only" || name == "web.names") && isArray:
		var all []json.RawMessage
		if json.Unmarshal(raw, &all) == nil {
			good := []string{}
			for _, e := range all {
				var s string
				if json.Unmarshal(e, &s) == nil {
					good = append(good, s)
				} else {
					l.wrongType(name)
				}
			}
			raw, _ = json.Marshal(good)
		}
	default:
		var obj map[string]json.RawMessage
		if json.Unmarshal(raw, &obj) == nil && len(obj) > 0 {
			for _, k := range sortedKeys(obj) {
				l.walk(append(path[:len(path):len(path)], k), obj[k])
			}
			return
		}
	}
	var v interface{} = raw
	for i := len(path) - 1; i >= 0; i-- {
		v = map[string]interface{}{path[i]: v}
	}
	b, err := json.Marshal(v)
	if err == nil {
		// A copy: a failed value may leave the target half changed.
		next := *l.fd
		next.Config = clone(l.fd.Config)
		if err = json.Unmarshal(b, &next); err == nil {
			*l.fd = next
			return
		}
	}
	l.wrongType(name)
}

func (l *lenient) wrongType(field string) {
	switch field {
	case "mail", "mail.server", "mail.port", "mail.security", "mail.preset", "mail.from":
		l.mailOff = true
	}
	if l.seen[field] {
		return
	}
	l.seen[field] = true
	l.problems = append(l.problems, i18n.E("err.cfg.type", "field", field))
}

// rules keeps a rule with a wrong value, but switches it off; an entry that is not a
// rule at all is dropped.
func (l *lenient) rules(raw json.RawMessage) {
	var all []json.RawMessage
	if err := json.Unmarshal(raw, &all); err != nil {
		l.wrongType("alarm.rules")
		return
	}
	rules := []AlarmRule{}
	for i, e := range all {
		var r AlarmRule
		if err := json.Unmarshal(e, &r); err != nil {
			l.wrongType(fmt.Sprintf("alarm.rules[%d]", i+1))
			if !bytes.HasPrefix(bytes.TrimSpace(e), []byte("{")) {
				continue
			}
			r.Enabled = false
		}
		rules = append(rules, r)
	}
	l.fd.Alarm.Rules = rules
}
