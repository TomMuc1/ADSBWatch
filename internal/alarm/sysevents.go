package alarm

import (
	"time"

	"adsbwatch/internal/i18n"
)

// UndervoltageEvery is the shortest gap between two undervoltage events.
const UndervoltageEvery = time.Hour

// Event keys of EventTick (SPEC 3, 8); the weekly summary reads them back.
const (
	EventUndervoltage    = "event.undervoltage"
	EventReceiverOffline = "event.receiver_offline" // argument "since": start of the outage, UTC ms
	EventReceiverOnline  = "event.receiver_online"
)

// EventTick records system events independent of the system alarm setting: undervoltage
// (warn, at most one per UndervoltageEvery) and the receiver going offline (warn, same
// condition as the system alarm) and coming back (info). Call about once per second from the
// same goroutine as Tick; does nothing without Event.
func (e *Engine) EventTick(online bool, offlineSince time.Time, undervoltage bool, now time.Time) {
	if e.Event == nil {
		return
	}
	if undervoltage && (e.lastUndervoltage.IsZero() || now.Sub(e.lastUndervoltage) >= UndervoltageEvery) {
		e.lastUndervoltage = now
		e.Event(now, "warn", i18n.PackKey(EventUndervoltage))
	}
	e.checkOutage()
	limit := time.Duration(e.Store.Get().Receiver.OfflineMinutes) * time.Minute
	switch {
	case !online && !offlineSince.IsZero() && !e.offlineEvent && now.Sub(offlineSince) >= limit:
		e.offlineEvent, e.outageChecked = true, true
		e.Event(now, "warn", i18n.PackKey(EventReceiverOffline, "since", offlineSince.UnixMilli()))
	case online && e.offlineEvent:
		e.offlineEvent = false
		e.Event(now, "info", i18n.PackKey(EventReceiverOnline))
	}
}

// checkOutage asks once after the start for an outage recorded before: it is not reported again, but needs its
// end. Until the database answers, the next tick asks again.
func (e *Engine) checkOutage() {
	if e.offlineEvent || e.outageChecked || e.OutageOpen == nil {
		return
	}
	if open, err := e.OutageOpen(); err == nil {
		e.outageChecked, e.offlineEvent, e.outageBefore = true, open, open
	}
}
