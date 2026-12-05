package config

// The time zone of everything shown, mailed and scheduled (SPEC 2).

import (
	"os"
	"strings"
	"time"
)

// legacyZone is what installations from before the time zone setting used.
const legacyZone = "Europe/Berlin"

// Where the system keeps its zone; tests use their own files.
var (
	etcTimezone  = "/etc/timezone"
	etcLocaltime = "/etc/localtime"
)

// validZone reports whether name is a zone of the database. "Local" is not a name.
func validZone(name string) bool {
	if name == "" || name == "Local" {
		return false
	}
	_, err := time.LoadLocation(name)
	return err == nil
}

// SystemZone returns the IANA name of the zone of this computer: the variable TZ, else
// /etc/timezone, else the target of the link /etc/localtime. "UTC" if none of them
// names a known zone.
func SystemZone() string {
	name := strings.TrimPrefix(os.Getenv("TZ"), ":")
	if name == "" {
		if b, err := os.ReadFile(etcTimezone); err == nil {
			name = strings.TrimSpace(string(b))
		}
	}
	if name == "" {
		if target, err := os.Readlink(etcLocaltime); err == nil {
			if i := strings.LastIndex(target, "zoneinfo/"); i >= 0 {
				name = target[i+len("zoneinfo/"):]
			}
		}
	}
	if !validZone(name) {
		return "UTC"
	}
	return name
}

// ZoneName is the configured zone, or the system's if none is set.
func (c Config) ZoneName() string {
	if validZone(c.Timezone) {
		return c.Timezone
	}
	return SystemZone()
}

// Location is the zone of ZoneName. Read it where it is used: it changes without a restart.
func (c Config) Location() *time.Location {
	loc, err := time.LoadLocation(c.ZoneName())
	if err != nil {
		return time.UTC
	}
	return loc
}
