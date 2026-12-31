package config

import (
	"net"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// MaxPushTargets is the number of targets our receiver takes.
const MaxPushTargets = 5

const maxPushName = 60

// PushTarget is another computer that gets what our receiver dump1090-aw hears. Reduced leaves out most repetitions.
type PushTarget struct {
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
	Host    string `json:"host"` // name or address, IPv6 without brackets
	Port    int    `json:"port"`
	Reduced bool   `json:"reduced"`
}

var (
	pushLabel  = regexp.MustCompile(`^[A-Za-z0-9_]([A-Za-z0-9_-]{0,61}[A-Za-z0-9_])?$`)
	numberHost = regexp.MustCompile(`^[0-9.]*$`)
)

// pushHost reports whether the receiver takes host as a name or an address; it has the same rules
// (adsb_receiver/src/outputs/push/mod.rs).
func pushHost(host string) bool {
	if strings.Contains(host, ":") || numberHost.MatchString(host) {
		return net.ParseIP(host) != nil
	}
	if len(host) > 253 {
		return false
	}
	for _, l := range strings.Split(strings.TrimSuffix(host, "."), ".") {
		if !pushLabel.MatchString(l) {
			return false
		}
	}
	return true
}

// checkPush holds the rules of the targets. One that is switched off may be unfinished.
func (c *Config) checkPush(add problemFunc) {
	if len(c.Push) > MaxPushTargets {
		add(func() { c.Push = c.Push[:MaxPushTargets] }, "err.push.max", "max", MaxPushTargets)
	}
	seen := map[string]bool{}
	for i, t := range c.Push {
		i, n := i, i+1
		off := func() {
			if i < len(c.Push) {
				c.Push[i].Enabled = false
			}
		}
		if utf8.RuneCountInString(t.Name) > maxPushName || strings.IndexFunc(t.Name, unicode.IsControl) >= 0 {
			add(func() {
				if i < len(c.Push) {
					c.Push[i].Name = ""
				}
			}, "err.push.name", "n", n, "max", maxPushName, "index", i)
		}
		if !t.Enabled {
			continue
		}
		if !pushHost(t.Host) {
			add(off, "err.push.host", "n", n, "index", i)
		}
		if t.Port < 1 || t.Port > 65535 {
			add(off, "err.push.port", "n", n, "index", i)
		}
		place := strings.ToLower(t.Host) + " " + strconv.Itoa(t.Port)
		if seen[place] {
			add(off, "err.push.twice", "n", n, "index", i)
		}
		seen[place] = true
	}
}

// PushLine returns the targets that are switched on as our receiver and its helper want them, separated by spaces.
func (c Config) PushLine() string {
	var out []string
	for _, t := range c.Push {
		if !t.Enabled {
			continue
		}
		host, protocol := t.Host, "beast_out"
		if strings.Contains(host, ":") {
			host = "[" + host + "]"
		}
		if t.Reduced {
			protocol = "beast_reduce_out"
		}
		out = append(out, host+","+strconv.Itoa(t.Port)+","+protocol)
	}
	return strings.Join(out, " ")
}
