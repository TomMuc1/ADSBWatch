package ownreceiver

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// PushVersion is the first version of our receiver that sends to other computers.
const PushVersion = "1.2.0"

const (
	connectorsAge = 30 * time.Second // the receiver writes them every 5 s
	connecting    = 10 * time.Second // a target is not called unreachable before
)

// Target is how our receiver gets on with a target.
type Target struct {
	State   string `json:"state"` // off, applying, connected or unreachable
	SinceMS int64  `json:"since_ms,omitempty"`
	Rate    int64  `json:"rate"` // bytes per second
}

// CanPush reports whether a version of our receiver sends to other computers.
func CanPush(version string) bool {
	have, need := strings.Split(version, "."), strings.Split(PushVersion, ".")
	for i, n := range need {
		if i >= len(have) {
			return false
		}
		a, err := strconv.Atoi(have[i])
		b, _ := strconv.Atoi(n)
		if err != nil || a != b {
			return err == nil && a > b
		}
	}
	return true
}

// TargetStates returns the state of each target. enabled says which ones are switched on, line is config.PushLine and
// st the state of the receiver: until it has taken over the line, nothing is known about them.
func (c *Control) TargetStates(enabled []bool, line string, st State, now time.Time) []Target {
	var f struct {
		Connectors []struct {
			Connected bool  `json:"connected"`
			Since     int64 `json:"since"`
			Rate      int64 `json:"bytes_per_second"`
		} `json:"connectors"`
	}
	name, count := filepath.Join(filepath.Dir(c.jobs), "dump1090-aw", "connectors.json"), 0
	for _, on := range enabled {
		if on {
			count++
		}
	}
	known := false
	if fi, err := os.Stat(name); err == nil && now.Sub(fi.ModTime()).Abs() < connectorsAge {
		b, err := os.ReadFile(name)
		known = err == nil && json.Unmarshal(b, &f) == nil && len(f.Connectors) == count && st.Connectors == line
	}
	if j, _, ok := c.readJob(); ok && j.Running {
		known = false
	}
	out, n := []Target{}, 0
	for _, on := range enabled {
		t := Target{State: "off"}
		if on {
			t.State = "applying"
			if known {
				x := f.Connectors[n]
				if x.Connected {
					t = Target{State: "connected", SinceMS: x.Since * 1000, Rate: x.Rate}
				} else if now.Sub(time.Unix(x.Since, 0)) >= connecting {
					t = Target{State: "unreachable", SinceMS: x.Since * 1000}
				}
			}
			n++
		}
		out = append(out, t)
	}
	return out
}
