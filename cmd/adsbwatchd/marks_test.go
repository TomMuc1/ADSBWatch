package main

import (
	"errors"
	"testing"

	"adsbwatch/internal/i18n"
	"adsbwatch/internal/ownreceiver"
	"adsbwatch/internal/store"
)

func TestReceiverMark(t *testing.T) {
	ours := ownreceiver.State{InUse: "dump1090-aw", Installed: "1.2.0", Gain: "40.2"}
	other := ownreceiver.State{InUse: "readsb", Installed: "1.2.0", Gain: "40.2"}
	none := ownreceiver.State{InUse: "none"}
	down := errors.New("no answer")
	for _, c := range []struct {
		action string
		st     ownreceiver.State
		err    error
		kind   string
		text   string
	}{
		{"enable", ours, nil, store.MarkReceiver, "Receiver: dump1090-aw 1.2.0"},
		{"enable", none, down, store.MarkReceiver, "Receiver switched to dump1090-aw"},
		{"update", ours, nil, store.MarkReceiver, "Receiver: dump1090-aw 1.2.0"},
		{"update", other, nil, "", ""}, // not in use: the reception stays the same
		{"disable", other, nil, store.MarkReceiver, "Receiver: readsb"},
		{"disable", none, nil, store.MarkReceiver, "Receiver switched back from dump1090-aw to the previous one"},
		{"remove", other, nil, store.MarkReceiver, "Receiver dump1090-aw removed"},
		{"gain", ours, nil, store.MarkGain, "Gain 40.2 dB"},
		{"gain", other, nil, "", ""}, // never the gain of another decoder
		{"location", ours, nil, "", ""},
	} {
		if kind, text := receiverMark(c.action, c.st, c.err); kind != c.kind || i18n.Unpack("en", text) != c.text {
			t.Errorf("%s %+v: %q %q", c.action, c.st, kind, i18n.Unpack("en", text))
		}
	}
}
