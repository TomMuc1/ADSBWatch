// Package config holds the persistent settings (SPEC 4) in one file,
// config.json (mode 0600 on the Mac, 0640 on the Pi), including the SMTP
// password. The password is not part of Config, so it never reaches the API,
// logs or Git (see secrets.go).
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"adsbwatch/internal/i18n"
	"adsbwatch/internal/selection"
	"adsbwatch/internal/units"
)

const FileName = "config.json"

// MaxRadiusKm is the largest radius of the storage zone and of an alert rule.
// A storage zone radius of 0 means: store nothing.
const MaxRadiusKm = 600

type Receiver struct {
	URL            string  `json:"url"`
	IntervalSec    float64 `json:"interval_sec"`
	OfflineMinutes int     `json:"offline_minutes"`
}

// House: Lat/Lon are nil until set. ElevationM is optional and reserved for later use
// (not used anywhere). Old config files may still contain near_radius_m and qnh_hpa
// (removed in K6); unknown fields are ignored on load.
type House struct {
	Lat        *float64 `json:"lat"`
	Lon        *float64 `json:"lon"`
	ElevationM *float64 `json:"elevation_m"`
}

// Zone is the storage zone. Selection limits what is stored to some aircraft (SPEC 6).
type Zone struct {
	RadiusKm    float64 `json:"radius_km"`
	HeightFromM float64 `json:"height_from_m"` // flight altitude, m
	HeightToM   float64 `json:"height_to_m"`
	selection.Selection
}

// Web: Names are further names the pages may be opened under (SPEC 1), next to those of a home network.
type Web struct {
	Port  int      `json:"port"`
	Names []string `json:"names"`
}

// MaxWebNames is the number of Web.Names.
const MaxWebNames = 10

var webName = regexp.MustCompile(`^(?i)[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*$`)

// Database: Path is empty for the default (<config dir>/adsbwatch.db). Validation never
// touches the disk, so a missing drive cannot prevent the service from starting.
// MaxGB is the largest size of the overflight database in GB (1024³ bytes), 0 = no limit.
type Database struct {
	Path  string `json:"path"`
	MaxGB int    `json:"max_gb"`
}

// BytesPerGB is the unit of MaxGB; only tests change it.
var BytesPerGB = int64(1) << 30

// LimitBytes is MaxGB in bytes.
func (d Database) LimitBytes() int64 { return int64(d.MaxGB) * BytesPerGB }

// MaxDBGB is the largest limit that can be set for the overflight database.
const MaxDBGB = 10

// MaxReflistURLs is the number of addresses the aircraft list can be built from.
const MaxReflistURLs = 3

// Reflist: URLs are the addresses the aircraft list was last loaded from, in order of
// precedence; the default is a suggestion (SPEC 3a). Only their form is checked here, they
// are used when the list is loaded.
type Reflist struct {
	URLs []string `json:"urls"`
}

// UnmarshalJSON also reads the single "url" of versions before 1.12.0 (config.json and
// backups) as the first address. Empty addresses are dropped.
func (r *Reflist) UnmarshalJSON(b []byte) error {
	var raw struct {
		URLs *[]string `json:"urls"`
		URL  *string   `json:"url"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	switch {
	case raw.URLs != nil:
		r.URLs = *raw.URLs
	case raw.URL != nil:
		r.URLs = []string{*raw.URL}
	}
	r.URLs = nonEmpty(r.URLs)
	return nil
}

// nonEmpty returns the entries that are not blank, trimmed; never nil.
func nonEmpty(in []string) []string {
	out := []string{}
	for _, u := range in {
		if u = strings.TrimSpace(u); u != "" {
			out = append(out, u)
		}
	}
	return out
}

// DefaultReflistURL is the suggested address of the aircraft list.
const DefaultReflistURL = "https://github.com/wiedehopf/tar1090-db/raw/csv/aircraft.csv.gz"

type Config struct {
	// Language of the web interface and the mails: en, de, fr, es, nl, it or pt.
	Language string `json:"language"`
	// Units shown in the web interface and the mails: metric, imperial or aviation.
	// Stored values and the API are always metric.
	Units string `json:"units"`
	// Timezone is an IANA name for everything shown, mailed and scheduled; "" = the
	// zone of this computer.
	Timezone string   `json:"timezone"`
	Receiver Receiver `json:"receiver"`
	House    House    `json:"house"`
	Zone     Zone     `json:"zone"`
	Web      Web      `json:"web"`
	Database Database `json:"database"`
	Alarm    Alarm    `json:"alarm"`
	Mail     Mail     `json:"mail"`
	Reflist  Reflist  `json:"reflist"`
	Display  Display  `json:"display"`
	// Push are the targets of our receiver; nil until somebody enters one. Until then they are not passed on to it.
	Push []PushTarget `json:"push"`
	// Update: look for a new version once a day.
	Update Update `json:"update"`
}

// Update has what concerns new versions of ADSBWatch; they are never installed without a click.
type Update struct {
	Daily bool `json:"daily"`
}

// Default returns the built-in defaults.
func Default() Config {
	return Config{
		Language: i18n.Default,
		Units:    units.Metric,
		Receiver: Receiver{URL: "http://localhost:8080/data/aircraft.json", IntervalSec: 1, OfflineMinutes: 5},
		House:    House{},
		Zone:     Zone{RadiusKm: 3, HeightFromM: 0, HeightToM: 2000, Selection: selection.Selection{Only: []string{}}},
		Web:      Web{Port: 8090, Names: []string{}},
		Database: Database{},
		Reflist:  Reflist{URLs: []string{DefaultReflistURL}},
		Display:  DefaultDisplay(),
		Update:   Update{Daily: true},
		Alarm:    Alarm{Rules: []AlarmRule{}, SystemAlarms: true, Reception: true},
		Mail:     Mail{Send: true, Preset: "web.de", Server: "smtp.web.de", Port: 587, Security: "starttls", Recipients: []string{}, MaxPerHour: 20},
	}
}

// HouseSet reports whether the house position is complete.
func (c Config) HouseSet() bool {
	return c.House.Lat != nil && c.House.Lon != nil
}

// Validate returns all problems found, one per entry. The errors are *i18n.Error:
// Error() is English, i18n.Msg translates them.
func (c Config) Validate() []error { return c.check(false) }

// problemFunc reports a problem and, when repairing, applies its correction.
type problemFunc func(fix func(), key string, a ...interface{})

// check holds every rule of the settings together with its correction. With repair the
// invalid values are replaced (SPEC 4); without it nothing is changed.
func (c *Config) check(repair bool) []error {
	var e []error
	add := problemFunc(func(fix func(), key string, a ...interface{}) {
		e = append(e, i18n.E(key, a...))
		if repair {
			fix()
		}
	})
	def := Default()
	noHouse := func() { c.House.Lat, c.House.Lon = nil, nil }
	if !i18n.Valid(c.Language) {
		add(func() { c.Language = def.Language }, "err.cfg.language")
	}
	if !units.Valid(c.Units) {
		add(func() { c.Units = def.Units }, "err.cfg.units")
	}
	if c.Timezone != "" && !validZone(c.Timezone) {
		add(func() { c.Timezone = def.Timezone }, "err.timezone")
	}
	if !WebAddress(c.Receiver.URL) {
		key := "err.cfg.receiver_url"
		if strings.Contains(c.Receiver.URL, "@") { // the message must not repeat the address
			key = "err.cfg.receiver_login"
		}
		add(func() { c.Receiver.URL = def.Receiver.URL }, key)
	}
	if c.Receiver.IntervalSec < 0.2 || c.Receiver.IntervalSec > 60 {
		add(func() { c.Receiver.IntervalSec = def.Receiver.IntervalSec }, "err.cfg.interval")
	}
	if c.Receiver.OfflineMinutes < 1 || c.Receiver.OfflineMinutes > 1440 {
		add(func() { c.Receiver.OfflineMinutes = def.Receiver.OfflineMinutes }, "err.cfg.offline")
	}
	if (c.House.Lat == nil) != (c.House.Lon == nil) {
		add(noHouse, "err.cfg.house_both")
	}
	if c.House.Lat != nil && (*c.House.Lat < -90 || *c.House.Lat > 90) {
		add(noHouse, "err.cfg.house_lat")
	}
	if c.House.ElevationM != nil && (*c.House.ElevationM < -500 || *c.House.ElevationM > 9000) {
		add(func() { c.House.ElevationM = nil }, "err.cfg.house_elevation")
	}
	if c.House.Lon != nil && (*c.House.Lon < -180 || *c.House.Lon > 180) {
		add(noHouse, "err.cfg.house_lon")
	}
	if c.Zone.RadiusKm < 0 || c.Zone.RadiusKm > MaxRadiusKm {
		add(func() { c.Zone.RadiusKm = def.Zone.RadiusKm }, "err.cfg.zone_radius")
	}
	if c.Zone.HeightFromM >= c.Zone.HeightToM {
		add(func() { c.Zone.HeightFromM, c.Zone.HeightToM = def.Zone.HeightFromM, def.Zone.HeightToM }, "err.cfg.zone_height")
	}
	entries, bad := splitEntries(c.Zone.Only)
	for _, b := range bad {
		add(func() { c.Zone.Only = entries }, "err.selection.entry", "where", i18n.E("settings.zone"), "entry", b)
	}
	if c.Web.Port < 1024 || c.Web.Port > 65535 {
		add(func() { c.Web.Port = def.Web.Port }, "err.cfg.web_port")
	}
	names, wrong := []string{}, []string{}
	for _, n := range c.Web.Names {
		if webName.MatchString(n) && len(n) <= 253 {
			names = append(names, n)
		} else {
			wrong = append(wrong, n)
		}
	}
	for _, n := range wrong {
		add(func() { c.Web.Names = names }, "err.cfg.web_name", "name", n)
	}
	if len(names) > MaxWebNames {
		add(func() { c.Web.Names = names[:MaxWebNames] }, "err.cfg.web_names", "max", MaxWebNames)
	}
	if p := c.Database.Path; p != "" {
		noPath := func() { c.Database.Path = def.Database.Path }
		switch {
		case !filepath.IsAbs(p):
			add(noPath, "err.cfg.db_abs")
		case len(p) > 1024 || strings.ContainsAny(p, "\x00\r\n"):
			add(noPath, "err.cfg.db_invalid")
		case strings.HasSuffix(p, "/"):
			add(noPath, "err.cfg.db_dir")
		}
	}
	if c.Database.MaxGB < 0 || c.Database.MaxGB > MaxDBGB {
		add(func() { c.Database.MaxGB = def.Database.MaxGB }, "err.cfg.db_max", "max", MaxDBGB)
	}
	good := []string{}
	for _, a := range c.Reflist.URLs {
		if WebAddress(a) {
			good = append(good, a)
		}
	}
	badURL := len(good) < len(c.Reflist.URLs)
	keepURLs := func() {
		if len(good) > MaxReflistURLs {
			good = good[:MaxReflistURLs]
		}
		c.Reflist.URLs = good
	}
	if len(c.Reflist.URLs) > MaxReflistURLs {
		add(keepURLs, "err.cfg.reflist_urls", "max", MaxReflistURLs)
	}
	if badURL {
		add(keepURLs, "err.reflist.url")
	}
	c.Alarm.check(add)
	c.Mail.check(add)
	c.Display.check(add)
	c.checkPush(add)
	return e
}

// WebAddress reports whether s is an http or https address that can be asked. One with a name and a password is not:
// addresses are shown on the pages and logged (SPEC 2).
func WebAddress(s string) bool {
	u, err := url.Parse(s)
	if err != nil || len(s) > 2048 || u.Scheme != "http" && u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
		return false
	}
	if u.Port() == "" {
		return true
	}
	n, err := strconv.Atoi(u.Port())
	return err == nil && n >= 1 && n <= 65535
}

// splitEntries separates the entries that selection.Match can use from the others.
func splitEntries(all []string) (good, bad []string) {
	good = []string{}
	for _, e := range all {
		if selection.Valid(e) {
			good = append(good, e)
		} else {
			bad = append(bad, e)
		}
	}
	return good, bad
}

// ValidationError carries all validation problems.
type ValidationError struct{ Problems []error }

func (v *ValidationError) Error() string {
	s := make([]string, len(v.Problems))
	for i, p := range v.Problems {
		s[i] = p.Error()
	}
	return strings.Join(s, " ")
}

// Messages returns the problems translated into lang.
func (v *ValidationError) Messages(lang string) []string {
	s := make([]string, len(v.Problems))
	for i, p := range v.Problems {
		s[i] = i18n.Msg(lang, p)
	}
	return s
}

// Store keeps the current config, persists changes and notifies listeners.
type Store struct {
	path     string
	changing sync.Mutex // held during Change; taken before mu
	mu       sync.RWMutex
	cur      Config
	pw       string // mail password, stored in config.json but never part of Config
	// Settings lock (lock.go), stored the same way.
	lockHash, lockSecret string
	subs                 []func(old, new Config)
	// What Open had to replace; empty after the next successful Update (but see ChangeField).
	problems []error
	changed  int64 // see Changed
}

// Open loads dir/config.json. A missing file yields the defaults and is created.
// Missing fields in an existing file keep their default values. Invalid values are
// replaced in memory only and reported by Problems; the file stays as it is. Only a
// file that is not JSON fails. An old
// secrets.json next to it is merged in and deleted (see migrateSecrets).
func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	s := &Store{path: filepath.Join(dir, FileName), cur: Default()}
	b, err := os.ReadFile(s.path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		if err := s.write(s.cur); err != nil {
			return nil, err
		}
	case err != nil:
		return nil, err
	default:
		b = TrimBOM(b)
		fd := fileData{Config: s.cur}
		problems, err := decodeLenient(b, &fd)
		if err != nil {
			return nil, fmt.Errorf("%s is not a valid JSON file: %v", s.path, err)
		}
		s.cur, s.pw = fd.Config, fd.MailPassword
		s.lockHash, s.lockSecret = fd.SettingsPassword, fd.SettingsSecret
		if !hasField(b, "language") {
			// Installations from before the language setting were German only.
			s.cur.Language = "de"
		}
		if !hasField(b, "timezone") {
			s.cur.Timezone = legacyZone
		}
		oldLinks := fd.LinksVersion < linksVersion
		if oldLinks {
			s.cur.Display.Links = DefaultDisplay().Links
		}
		s.problems = append(problems, s.cur.check(true)...)
		// Written at once, so that it happens only once. Not with problems: the file
		// stays untouched until the settings are saved.
		if oldLinks && len(s.problems) == 0 {
			if err := s.write(s.cur); err != nil {
				return nil, err
			}
		}
	}
	if err := s.migrateSecrets(); err != nil {
		return nil, err
	}
	s.changed = time.Now().UnixMilli()
	return s, nil
}

// ReadDBPath returns the database path that Open(dir) would lead to, without writing anything.
func ReadDBPath(dir string) (string, error) {
	s := &Store{path: filepath.Join(dir, FileName), cur: Default()}
	b, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return s.DBPath(), nil
	}
	if err != nil {
		return "", err
	}
	fd := fileData{Config: s.cur}
	if _, err := decodeLenient(TrimBOM(b), &fd); err != nil {
		return "", fmt.Errorf("%s is not a valid JSON file: %v", s.path, err)
	}
	s.cur = fd.Config
	s.cur.check(true)
	return s.DBPath(), nil
}

// TrimBOM removes the mark that some editors, mostly on Windows, put before the text.
func TrimBOM(b []byte) []byte { return bytes.TrimPrefix(b, []byte("\ufeff")) }

// hasField reports whether the JSON object contains the field; path leads to it, one name per level.
// Like encoding/json, it ignores the case of the names.
func hasField(b []byte, path ...string) bool {
	var m map[string]json.RawMessage
	if json.Unmarshal(b, &m) != nil {
		return false
	}
	for k, v := range m {
		if strings.EqualFold(k, path[0]) && (len(path) == 1 || hasField(v, path[1:]...)) {
			return true
		}
	}
	return false
}

// Get returns a copy of the current config.
func (s *Store) Get() Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return clone(s.cur)
}

// Problems returns what Open found wrong in config.json and replaced.
func (s *Store) Problems() []error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]error(nil), s.problems...)
}

// Subscribe registers a callback invoked after each successful Update.
func (s *Store) Subscribe(f func(old, new Config)) {
	s.mu.Lock()
	s.subs = append(s.subs, f)
	s.mu.Unlock()
}

// Changed is when the settings were read or last saved (Unix ms): another value means maybe other settings.
func (s *Store) Changed() int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.changed
}

// Update replaces the settings, see Change.
func (s *Store) Update(c Config) error {
	return s.Change(func(cur *Config, _ *string) error { *cur = c; return nil })
}

// Change lets f change the current settings and the mail password, validates them, saves them atomically and
// notifies. Nothing changes on error. One change waits for the other, so that none is lost.
func (s *Store) Change(f func(c *Config, mailPassword *string) error) error { return s.change("", f) }

// ChangeField is Change for the one field f changes, named as in config.json ("reflist.urls"). Values that Open had to
// replace stay in the file and in Problems, except those of the field: nobody has looked at them.
func (s *Store) ChangeField(field string, f func(c *Config)) error {
	return s.change(field, func(c *Config, _ *string) error { f(c); return nil })
}

func (s *Store) change(field string, f func(c *Config, mailPassword *string) error) error {
	s.changing.Lock()
	defer s.changing.Unlock()
	old, pw := s.Get(), s.MailPassword()
	c := clone(old)
	if err := f(&c, &pw); err != nil {
		return err
	}
	if p := append(append(c.Validate(), c.Alarm.checkNew(old.Alarm)...), c.Mail.checkNew(old.Mail)...); len(p) > 0 {
		return &ValidationError{p}
	}
	s.mu.Lock()
	fd := s.data(c)
	fd.MailPassword = pw
	err, left := error(nil), []error(nil)
	if field == "" {
		err = writeAtomic(s.path, fd)
	} else {
		err = s.writeFields(fd, field)
		for i, of := range (&ValidationError{s.problems}).Fields() {
			var e *i18n.Error
			ofList := errors.As(s.problems[i], &e) && (e.Key == "err.cfg.reflist_urls" || e.Key == "err.reflist.url") // not in Fields
			if of != field && !(ofList && field == "reflist.urls") {
				left = append(left, s.problems[i])
			}
		}
	}
	if err != nil {
		s.mu.Unlock()
		return err
	}
	s.cur, s.pw, s.changed = clone(c), pw, time.Now().UnixMilli()
	s.problems = left
	subs := append([]func(old, new Config){}, s.subs...)
	s.mu.Unlock()
	for _, f := range subs {
		f(clone(old), clone(c))
	}
	return nil
}

// write saves c together with the current passwords. Callers hold s.mu (or own s exclusively).
func (s *Store) write(c Config) error {
	return writeAtomic(s.path, s.data(c))
}

// writeAtomic marshals v and replaces path atomically with mode FileMode
// (0600 on the Mac, 0640 on the Pi).
func writeAtomic(path string, v interface{}) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".cfg-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(FileMode); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func clone(c Config) Config {
	cp := func(p *float64) *float64 {
		if p == nil {
			return nil
		}
		v := *p
		return &v
	}
	c.House.Lat, c.House.Lon, c.House.ElevationM = cp(c.House.Lat), cp(c.House.Lon), cp(c.House.ElevationM)
	c.Zone.Only = append([]string{}, c.Zone.Only...)
	c.Web.Names = append([]string{}, c.Web.Names...)
	c.Alarm.Rules = append([]AlarmRule{}, c.Alarm.Rules...)
	for i := range c.Alarm.Rules {
		c.Alarm.Rules[i].Match = append([]string{}, c.Alarm.Rules[i].Match...)
	}
	c.Mail.Recipients = append([]string{}, c.Mail.Recipients...)
	c.Reflist.URLs = append([]string{}, c.Reflist.URLs...)
	if c.Push != nil {
		c.Push = append([]PushTarget{}, c.Push...)
	}
	return c
}

// DBFileName is the default database file name inside the config directory.
const DBFileName = "adsbwatch.db"

// DefaultDBPath is the database location used when no path is set.
func (s *Store) DefaultDBPath() string { return filepath.Join(filepath.Dir(s.path), DBFileName) }

// DBPath returns the effective database path.
func (s *Store) DBPath() string {
	if p := s.Get().Database.Path; p != "" {
		return p
	}
	return s.DefaultDBPath()
}
