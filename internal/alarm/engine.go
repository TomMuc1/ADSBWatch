package alarm

import (
	"context"
	"errors"
	"log"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"adsbwatch/internal/backup"
	"adsbwatch/internal/config"
	"adsbwatch/internal/einsatz"
	"adsbwatch/internal/geo"
	"adsbwatch/internal/i18n"
	"adsbwatch/internal/mailer"
	"adsbwatch/internal/selection"
	"adsbwatch/internal/store"
	"adsbwatch/internal/tracker"
)

// Entry is one protocol line about an alarm mail (SPEC 7: every attempt is logged).
type Entry struct {
	Time       time.Time `json:"time"`
	Trigger    time.Time `json:"-"`                 // when the rule fired (Time is the attempt time)
	PassID     *int64    `json:"pass_id,omitempty"` // zone pass in the database, if any
	Rule       string    `json:"rule"`              // rule name, RuleDigest or RuleSystem (older entries: "Sammelmail", "System")
	Aircraft   string    `json:"aircraft"`          // callsign or hex
	Hex        string    `json:"hex"`
	Recipients []string  `json:"recipients"`
	Status     string    `json:"status"`            // one of the Status* codes (older entries: German words)
	Attempt    int       `json:"attempt,omitempty"` // 1-based, only for sent/error/gave_up
	Error      string    `json:"error,omitempty"`
	// The aircraft when the rule fired; empty if unknown and for digest and system entries.
	Callsign     string `json:"callsign,omitempty"`
	Registration string `json:"registration,omitempty"`
	Einsatz      string `json:"einsatz,omitempty"` // code of einsatz.Classify
	EinsatzGrund string `json:"einsatz_grund,omitempty"`
	// Lowest flight altitude and smallest distance of the zone pass, if there is one.
	MinHeightM *float64 `json:"min_height_m,omitempty"`
	MinDistM   *float64 `json:"min_dist_m,omitempty"`
}

// Rule values of entries that do not belong to an alert rule; the pages translate them.
const (
	RuleDigest = "digest"
	RuleSystem = "system"
	// RuleSummary marks the weekly summary.
	RuleSummary = "summary"
)

// Status codes of the alert log; the pages translate them.
const (
	StatusSent        = "sent"
	StatusError       = "error"
	StatusGaveUp      = "gave_up"
	StatusSuppressed  = "suppressed"
	StatusNoRecipient = "no_recipient"
	StatusMailOff     = "mail_off" // "Send mails" is switched off
)

// DefaultRetry are the pauses before retries 1..3 (SPEC 7).
var DefaultRetry = []time.Duration{30 * time.Second, 2 * time.Minute, 10 * time.Minute}

const hourWindow = time.Hour

type ruleState struct {
	inside   bool
	mailed   bool
	lastMail time.Time
}

type suppressedAlarm struct {
	at   time.Time
	rule string
	name string
}

// Engine evaluates the alarm rules against the live tracks. Tick must be called from a
// single goroutine; mails are sent asynchronously.
type Engine struct {
	Store *config.Store
	// BaseURL returns the address for the detail link in the mail; it is called for every
	// mail. nil or "" means no link.
	BaseURL func() string
	// ReceiverURL returns the address in use, for the mails about the receiver; nil = the one
	// of the settings.
	ReceiverURL func() string
	// Lookup returns what is known about an aircraft (empty strings if nothing). It must
	// not block, so a registration that is not known yet stays missing in the mail. nil = none.
	Lookup func(hex string) (reg, typ, operator, flags string)
	// Send delivers one mail; nil means mailer.Send (injectable for tests).
	Send func(s mailer.Settings, to []string, m mailer.Message) error
	// Log receives protocol entries; may be called from several goroutines.
	Log   func(Entry)
	Retry []time.Duration // nil = DefaultRetry
	// Sleep waits for d or returns false when ctx ends; nil = real time (injectable for tests).
	Sleep func(ctx context.Context, d time.Duration) bool
	// Event records a system event (level, packed message); nil = none. Used by EventTick.
	Event func(now time.Time, level, msg string)
	// OutageOpen reports whether the newest recorded receiver event is "offline" (see the
	// function OutageOpen); EventTick then records "online" once the receiver is reachable.
	// nil = never.
	OutageOpen func() (bool, error)
	// Backup knows whether a backup is due, for the weekly mail; nil = not mentioned.
	Backup *backup.StateFile
	// Version is shown in the footer of the weekly mail; "" = "dev".
	Version string

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	state      map[string]*ruleState // key: lower(rule name) + "|" + hex
	sent       []time.Time           // alarm mails counted for the hourly limit
	suppressed []suppressedAlarm

	offline lasting // "receiver offline", until "online again"
	dbDown  lasting // "database unreachable", until "reachable again"

	warnMu sync.Mutex
	warns  map[string]warning // by subject, see warn

	outageBefore     bool      // OutageOpen has found an outage from before the start, SystemTick has not seen it yet
	offlineEvent     bool      // "receiver offline" event recorded, "online" pending
	outageChecked    bool      // OutageOpen answered (or this process recorded "offline")
	lastUndervoltage time.Time // last undervoltage event

	healthAt time.Time // hour in which ReceptionTick has looked

	weekMu    sync.Mutex
	weekDone  time.Time // Monday of the week whose summary is handled
	weekAgain time.Time // not before, after it could not be sent

	sending chan struct{} // holds one entry while a mail is being sent
}

// NewEngine creates an engine; call Close to stop pending retries.
func NewEngine(store *config.Store) *Engine {
	ctx, cancel := context.WithCancel(context.Background())
	return &Engine{Store: store, ctx: ctx, cancel: cancel, state: map[string]*ruleState{}, warns: map[string]warning{}, sending: make(chan struct{}, 1)}
}

// Close gives up pending retries, waits for running deliveries and logs both.
func (e *Engine) Close() {
	e.cancel()
	e.wg.Wait()
}

// Match reports whether a track currently satisfies the rule, apart from the mission. It needs a
// fresh position and a known flight altitude. lookup is Engine.Lookup (nil = nothing is known), only
// asked for an aircraft in the zone of the rule.
func Match(r config.AlarmRule, t *tracker.Track, now time.Time, houseLat, houseLon float64, lookup func(hex string) (reg, typ, operator, flags string)) bool {
	if !t.PosFresh(now) || t.Ground {
		return false
	}
	h, _, ok := geo.FlightAltM(t.AltBaro, t.AltGeom, false)
	if !ok || h < r.HeightFromM || h > r.HeightToM {
		return false
	}
	if geo.Haversine(houseLat, houseLon, *t.Lat, *t.Lon)/1000 > r.RadiusKm {
		return false
	}
	if r.Category != "" && !strings.EqualFold(r.Category, t.Category) {
		return false
	}
	if r.EmergencyOnly && !t.IsEmergency() {
		return false
	}
	if len(r.Match) == 0 {
		return true
	}
	var reg, typ string
	if lookup != nil {
		reg, typ, _, _ = lookup(t.Hex)
	}
	return selection.Match(r.Match, t.Hex, t.Flight, reg, typ)
}

func heightKnown(t *tracker.Track) bool {
	_, _, ok := geo.FlightAltM(t.AltBaro, t.AltGeom, t.Ground)
	return ok
}

// Tick evaluates all enabled rules for the given tracks at time now. It returns the aircraft (hex)
// whose flight is to be stored because a rule that wants that has fired, whether or not a mail goes out.
func (e *Engine) Tick(tracks []tracker.Track, now time.Time) (store []string) {
	cfg := e.Store.Get()
	if !cfg.HouseSet() {
		return nil
	}
	lat, lon := *cfg.House.Lat, *cfg.House.Lon
	active := map[string]bool{}
	for _, r := range cfg.Alarm.Rules {
		if !r.Enabled {
			continue
		}
		rk := strings.ToLower(r.Name)
		active[rk] = true
		for i := range tracks {
			t := &tracks[i]
			key := rk + "|" + t.Hex
			st := e.state[key]
			if Match(r, t, now, lat, lon, e.Lookup) {
				// Not (yet) the wanted mission: neither enters nor leaves, so a late
				// lookup still alerts and a changing classification does not mail twice.
				if r.Einsatz != "" {
					if code, _ := e.classify(t).code(); !einsatzMatches(r.Einsatz, code) {
						continue
					}
				}
				if st == nil {
					st = &ruleState{}
					e.state[key] = st
				}
				if !st.inside {
					st.inside = true
					lockout := time.Duration(r.LockoutMin) * time.Minute
					if !st.mailed || now.Sub(st.lastMail) >= lockout {
						st.mailed, st.lastMail = true, now
						e.trigger(cfg, r, t, now, lat, lon)
						if r.Store {
							store = append(store, t.Hex)
						}
					}
				}
			} else if st != nil && t.PosFresh(now) && (heightKnown(t) || geo.Haversine(lat, lon, *t.Lat, *t.Lon)/1000 > r.RadiusKm) {
				// Only a fresh position outside the zone counts as "left"; a stale
				// position or a missing altitude keeps the state until the track expires.
				st.inside = false
			}
		}
	}
	e.prune(active, tracks, cfg, now)
	e.flushSuppressed(cfg, now)
	return store
}

// prune drops state of removed/disabled rules and of aircraft that are gone and whose
// lockout has expired.
func (e *Engine) prune(active map[string]bool, tracks []tracker.Track, cfg config.Config, now time.Time) {
	present := map[string]bool{}
	for i := range tracks {
		present[tracks[i].Hex] = true
	}
	lock := map[string]time.Duration{}
	for _, r := range cfg.Alarm.Rules {
		if r.Enabled { // one that is off may repeat the name of another
			lock[strings.ToLower(r.Name)] = time.Duration(r.LockoutMin) * time.Minute
		}
	}
	for key, st := range e.state {
		i := strings.LastIndex(key, "|")
		rk, hex := key[:i], key[i+1:]
		if !active[rk] {
			delete(e.state, key)
			continue
		}
		if !present[hex] {
			st.inside = false // track expired = left the zone
			if now.Sub(st.lastMail) >= lock[rk] {
				delete(e.state, key)
			}
		}
	}
}

func (e *Engine) windowCount(now time.Time) int {
	cut := now.Add(-hourWindow)
	i := 0
	for i < len(e.sent) && !e.sent[i].After(cut) {
		i++
	}
	e.sent = e.sent[i:]
	return len(e.sent)
}

func (e *Engine) trigger(cfg config.Config, r config.AlarmRule, t *tracker.Track, now time.Time, lat, lon float64) {
	info := e.info(cfg, r, t, now, lat, lon)
	ent := Entry{Time: now, Trigger: now, Rule: r.Name, Aircraft: info.callsignOrHex(), Hex: t.Hex, Recipients: cfg.Mail.Recipients,
		Callsign: info.Callsign, Registration: info.Reg, Einsatz: info.Einsatz, EinsatzGrund: info.EinsatzGrund}
	e.dispatch(cfg, ent, info, now)
}

// dispatch logs and sends the mail of a fired alarm, or records why it did not go out.
func (e *Engine) dispatch(cfg config.Config, ent Entry, info Info, now time.Time) {
	if !cfg.Mail.Send {
		ent.Status = StatusMailOff
		e.log(ent)
		return
	}
	if len(cfg.Mail.Recipients) == 0 {
		ent.Status = StatusNoRecipient
		e.log(ent)
		return
	}
	if e.windowCount(now) >= cfg.Mail.MaxPerHour {
		e.suppressed = append(e.suppressed, suppressedAlarm{now, info.RuleName, info.Name()})
		ent.Status = StatusSuppressed
		e.log(ent)
		return
	}
	e.sent = append(e.sent, now)
	e.deliver(ent, mailer.Message{Subject: Subject(cfg.Language, cfg.Units, info), Text: Body(cfg.Language, cfg.Units, info),
		HTML: HTML(cfg.Language, cfg.Units, info, cfg.Display.Links)})
}

// flushSuppressed sends one summary mail once the hourly limit has room again.
func (e *Engine) flushSuppressed(cfg config.Config, now time.Time) {
	if !cfg.Mail.Send {
		e.suppressed = nil // already in the alert log; no late summary after switching on again
		return
	}
	if len(e.suppressed) == 0 || len(cfg.Mail.Recipients) == 0 || e.windowCount(now) >= cfg.Mail.MaxPerHour {
		return
	}
	lang, loc := cfg.Language, cfg.Location()
	var b strings.Builder
	b.WriteString(i18n.N(lang, "mail.summary.intro", len(e.suppressed), "max", cfg.Mail.MaxPerHour) + "\n\n")
	for _, s := range e.suppressed {
		b.WriteString(i18n.T(lang, "mail.summary.line", "time", s.at.In(loc).Format(i18n.T(lang, "fmt.datetime_short")),
			"name", s.name, "rule", s.rule) + "\n")
	}
	subj := i18n.N(lang, "mail.summary.subject", len(e.suppressed))
	e.suppressed = nil
	e.sent = append(e.sent, now)
	e.deliver(Entry{Time: now, Rule: RuleDigest, Aircraft: "-", Recipients: cfg.Mail.Recipients}, mailer.Message{Subject: subj, Text: b.String()})
}

type classified struct {
	reg, typ, operator string
	input              einsatz.Input
}

func (c classified) code() (code, reason string) { return einsatz.Classify(c.input) }

// classify looks the aircraft up and builds the same mission input as for the live list
// (web.aircraftDTOs).
func (e *Engine) classify(t *tracker.Track) classified {
	c := classified{input: einsatz.Input{Hex: t.Hex, Callsign: t.Flight, Category: t.Category}}
	if t.Squawk != "" {
		c.input.Squawks = []string{t.Squawk}
	}
	if e.Lookup != nil {
		c.reg, c.typ, c.operator, c.input.Flags = e.Lookup(t.Hex)
		c.input.Registration, c.input.Operator = c.reg, c.operator
	}
	return c
}

// einsatzMatches reports whether a mission code satisfies a rule filter.
func einsatzMatches(filter, code string) bool {
	mil := code == einsatz.Mil || code == einsatz.MilMaybe
	gov := code == einsatz.Gov || code == einsatz.GovMaybe
	switch filter {
	case config.EinsatzMil:
		return mil
	case config.EinsatzGov:
		return gov
	case config.EinsatzAny:
		return mil || gov
	}
	return filter == ""
}

func (e *Engine) info(cfg config.Config, r config.AlarmRule, t *tracker.Track, now time.Time, lat, lon float64) Info {
	i := Info{RuleName: r.Name, Time: now.In(cfg.Location()), Callsign: t.Flight, Hex: t.Hex, Squawk: t.Squawk}
	c := e.classify(t)
	i.Reg, i.Type, i.Operator = c.reg, c.typ, c.operator
	i.Einsatz, i.EinsatzGrund = c.code()
	if e.BaseURL != nil && cfg.Zone.RadiusKm > 0 { // without storing there is nothing to link to
		i.BaseURL = e.BaseURL()
	}
	if h, _, ok := geo.FlightAltM(t.AltBaro, t.AltGeom, false); ok {
		i.HeightM = &h
	}
	if t.AltBaro != nil {
		i.AltFt = t.AltBaro
	} else {
		i.AltFt = t.AltGeom
	}
	if t.HasPos() {
		d := geo.Haversine(lat, lon, *t.Lat, *t.Lon)
		km, br := d/1000, geo.Bearing(lat, lon, *t.Lat, *t.Lon)
		i.DistKm, i.Bearing = &km, &br
	}
	if t.GS != nil {
		v := *t.GS * 1.852
		i.SpeedKmh = &v
	}
	rate := t.BaroRate
	if rate == nil {
		rate = t.GeomRate
	}
	if rate != nil {
		v := *rate * 0.00508 // ft/min -> m/s
		i.ClimbMs = &v
	}
	return i
}

func (e *Engine) log(en Entry) {
	if e.Log != nil {
		e.Log(en)
	}
}

// deliver sends asynchronously with retries (30 s, 2 min, 10 min), logging each attempt.
func (e *Engine) deliver(ent Entry, msg mailer.Message) { e.deliverThen(ent, msg, func(bool) {}) }

// deliverThen is deliver and calls then at the end: done is false if the mail could not be sent.
func (e *Engine) deliverThen(ent Entry, msg mailer.Message, then func(done bool)) {
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		done := false
		defer func() { then(done) }()
		defer func() {
			if r := recover(); r != nil {
				log.Printf("alarm: sending: panic: %v\n%s", r, debug.Stack())
			}
		}()
		retry := e.Retry
		if retry == nil {
			retry = DefaultRetry
		}
		for attempt := 1; ; attempt++ {
			// One mail after the other: some servers refuse many connections at once.
			select {
			case e.sending <- struct{}{}:
			case <-e.ctx.Done():
				ent.Time, ent.Status = time.Now(), StatusGaveUp
				e.log(ent)
				return
			}
			if !e.Store.Get().Mail.Send { // switched off while waiting
				<-e.sending
				ent.Time, ent.Status = time.Now(), StatusMailOff
				e.log(ent)
				done = true
				return
			}
			err := func() error {
				defer func() { <-e.sending }()
				return e.sendOnce(ent.Recipients, msg)
			}()
			ent.Time, ent.Attempt = time.Now(), attempt
			ent.Error = i18n.Pack(err) // translated when shown
			var some *mailer.Rejected
			if err == nil || errors.As(err, &some) { // a retry would send it again to those who have it
				ent.Status = StatusSent
				e.log(ent)
				done = true
				return
			}
			if attempt > len(retry) {
				ent.Status = StatusGaveUp
				e.log(ent)
				return
			}
			ent.Status = StatusError
			e.log(ent)
			if !e.sleep(retry[attempt-1]) { // the service ends
				ent.Time, ent.Status = time.Now(), StatusGaveUp
				e.log(ent)
				return
			}
		}
	}()
}

func (e *Engine) sleep(d time.Duration) bool {
	if e.Sleep != nil {
		return e.Sleep(e.ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-e.ctx.Done():
		return false
	}
}

// sendOnce reads the current mail settings (so a corrected password helps retries).
func (e *Engine) sendOnce(to []string, msg mailer.Message) error {
	c := e.Store.Get()
	from := c.Mail.Sender()
	if from == "" {
		return i18n.E("err.mail.no_sender")
	}
	send := e.Send
	if send == nil {
		send = mailer.Send
	}
	return send(mailer.Settings{
		Server: c.Mail.Server, Port: c.Mail.Port, Security: c.Mail.Security,
		User: c.Mail.User, Password: e.Store.MailPassword(), From: from, Timeout: 30 * time.Second,
	}, to, msg)
}

// lasting is what is known of the system alarm about something that goes on: whether its mail is out and whether it
// is in the alert log. While no mail can go out it is only listed, once; the mail follows as soon as one can.
type lasting struct{ mailed, listed bool }

func (l lasting) due(can bool) bool { return !l.mailed && (can || !l.listed) }

func (l *lasting) note(can bool) { l.mailed, l.listed = l.mailed || can, true }

// over ends it and reports whether that is news: not if only the start was missed.
func (l *lasting) over(can bool) bool {
	news := l.mailed || l.listed && !can
	*l = lasting{}
	return news
}

// canMail reports whether mails go out and to somebody.
func canMail(cfg config.Config) bool { return cfg.Mail.Send && len(cfg.Mail.Recipients) > 0 }

// SystemTick sends the system alarms "receiver offline" (after Receiver.OfflineMinutes without
// data) and "receiver online again". Call about once
// per second from the same goroutine as Tick.
func (e *Engine) SystemTick(online bool, offlineSince time.Time, lastErr string, now time.Time) {
	cfg := e.Store.Get()
	if !cfg.Alarm.SystemAlarms {
		e.offline, e.outageBefore = lasting{}, false
		return
	}
	lang, can := cfg.Language, canMail(cfg)
	ent := Entry{Time: now, Rule: RuleSystem, Aircraft: "-", Recipients: cfg.Mail.Recipients}
	if e.checkOutage(); e.outageBefore {
		e.outageBefore = false
		e.offline.note(can) // reported before a restart, its end may have come meanwhile
	}
	switch {
	case !online && !offlineSince.IsZero() && e.offline.due(can) &&
		now.Sub(offlineSince) >= time.Duration(cfg.Receiver.OfflineMinutes)*time.Minute:
		e.offline.note(can)
		body := i18n.T(lang, "mail.offline.body", "url", e.receiverURL(cfg), "time", stamp(lang, offlineSince.In(cfg.Location()))) + "\n"
		if lastErr != "" {
			body += i18n.T(lang, "mail.offline.last_error", "error", i18n.Unpack(lang, lastErr)) + "\n"
		}
		e.systemText(ent, cfg, i18n.T(lang, "mail.offline.subject"), body)
	case online && e.offline.over(can):
		e.systemText(ent, cfg, i18n.T(lang, "mail.online.subject"),
			i18n.T(lang, "mail.online.body", "url", e.receiverURL(cfg), "time", stamp(lang, now.In(cfg.Location())))+"\n")
	}
}

func (e *Engine) receiverURL(cfg config.Config) string {
	if e.ReceiverURL != nil {
		return e.ReceiverURL()
	}
	return cfg.Receiver.URL
}

// systemText sends a plain text system mail (see system).
func (e *Engine) systemText(ent Entry, cfg config.Config, subject, body string) {
	e.system(ent, cfg, mailer.Message{Subject: subject, Text: body})
}

func (e *Engine) system(ent Entry, cfg config.Config, msg mailer.Message) {
	e.systemThen(ent, cfg, msg, func(bool) {})
}

// systemThen is system and calls then as deliverThen does. Without mails or recipients it is done, too.
func (e *Engine) systemThen(ent Entry, cfg config.Config, msg mailer.Message, then func(done bool)) {
	if !cfg.Mail.Send {
		ent.Status = StatusMailOff
		ent.Error = msg.Subject
		e.log(ent)
		then(true)
		return
	}
	if len(cfg.Mail.Recipients) == 0 {
		ent.Status = StatusNoRecipient
		ent.Error = msg.Subject
		e.log(ent)
		then(true)
		return
	}
	e.deliverThen(ent, msg, then)
}

// DBGrace is how long the database must be unreachable before the system alarm is sent
// (a short hiccup or a slow drive at start-up must not mail).
const DBGrace = time.Minute

// DBTick sends the system alarms "database unreachable" (after DBGrace of continuous failure)
// and "reachable again". Call about once per second from the same goroutine as Tick.
func (e *Engine) DBTick(failing bool, since time.Time, lastErr string, now time.Time) {
	cfg := e.Store.Get()
	if !cfg.Alarm.SystemAlarms {
		e.dbDown = lasting{}
		return
	}
	lang, can := cfg.Language, canMail(cfg)
	ent := Entry{Time: now, Rule: RuleSystem, Aircraft: "-", Recipients: cfg.Mail.Recipients}
	switch {
	case failing && !since.IsZero() && e.dbDown.due(can) && now.Sub(since) >= DBGrace:
		e.dbDown.note(can)
		body := i18n.T(lang, "mail.db_down.body", "time", stamp(lang, since.In(cfg.Location()))) + "\n"
		if lastErr != "" {
			body += i18n.T(lang, "mail.db_down.error", "error", i18n.Unpack(lang, lastErr)) + "\n"
		}
		body += i18n.T(lang, "mail.db_down.buffer", "max", store.MaxBuffered) + "\n"
		e.systemText(ent, cfg, i18n.T(lang, "mail.db_down.subject"), body)
	case !failing && e.dbDown.over(can):
		e.systemText(ent, cfg, i18n.T(lang, "mail.db_up.subject"),
			i18n.T(lang, "mail.db_up.body", "time", stamp(lang, now.In(cfg.Location())))+"\n")
	}
}
