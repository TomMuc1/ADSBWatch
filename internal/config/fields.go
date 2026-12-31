package config

import (
	"errors"
	"fmt"
	"strings"

	"adsbwatch/internal/i18n"
)

// fieldOf names the field of the settings page (its id, or its name within a rule) for each problem of Validate.
var fieldOf = map[string]string{
	"err.cfg.language": "language", "err.cfg.units": "units", "err.timezone": "timezone",
	"err.cfg.receiver_url": "receiver.url", "err.cfg.receiver_login": "receiver.url", "err.cfg.interval": "receiver.interval_sec", "err.cfg.offline": "receiver.offline_minutes",
	"err.cfg.house_both": "house.lat", "err.cfg.house_lat": "house.lat", "err.cfg.house_lon": "house.lon", "err.cfg.house_elevation": "house.elevation_m",
	"err.cfg.zone_radius": "zone.radius_km", "err.cfg.zone_height": "zone.height_from_m", "err.selection.entry": "zone.only",
	"err.cfg.web_port": "web.port", "err.cfg.web_port_taken": "web.port", "err.cfg.web_name": "web.names", "err.cfg.web_names": "web.names", "err.cfg.db_max": "database.max_gb",
	"err.cfg.label_name": "display.labels.name",
	"err.mail.preset":    "mail.preset", "err.mail.server": "mail.server", "err.mail.port": "mail.port", "err.mail.security": "mail.security",
	"err.mail.from": "mail.from", "err.mail.recipient": "mail.recipients", "err.mail.max_per_hour": "mail.max_per_hour",
	"err.rule.name_missing": "name", "err.rule.name_twice": "name", "err.rule.name_long": "name", "err.rule.name_reserved": "name", "err.mail.plain_user": "mail.user", "err.mail.password_again": "mail_password", "err.rule.radius": "radius_km", "err.rule.height": "height_from_m",
	"err.push.max": "pushadd", "err.push.name": "name", "err.push.host": "host", "err.push.port": "port", "err.push.twice": "host",
	"err.rule.category": "category", "err.rule.einsatz": "einsatz", "err.rule.lockout": "lockout_min",
}

// Fields returns the field of each of Messages, "" for one without; one of an alert rule is
// "rules.<index>.<field>", one of a target "push.<index>.<field>". The page marks them.
func (v *ValidationError) Fields() []string {
	out := []string{}
	for _, p := range v.Problems {
		var e *i18n.Error
		if !errors.As(p, &e) {
			out = append(out, "")
			continue
		}
		name := fieldOf[e.Key]
		if e.Key == "err.cfg.type" { // from config.json itself: the names there are those of the page
			name = fmt.Sprint(e.Args[1])
			var n int
			if _, err := fmt.Sscanf(name, "alarm.rules[%d]", &n); err == nil {
				name = fmt.Sprintf("rules.%d.name", n-1)
			}
		}
		for i := 0; i+1 < len(e.Args); i += 2 {
			switch e.Args[i] {
			case "index":
				if name == "zone.only" { // the same check for the entries of a rule
					name = "match"
				}
				list := "rules"
				if strings.HasPrefix(e.Key, "err.push.") {
					list = "push"
				}
				name = fmt.Sprintf("%s.%v.%s", list, e.Args[i+1], name)
			case "field":
				var f *i18n.Error
				if x, ok := e.Args[i+1].(error); ok && e.Key == "err.cfg.link" && errors.As(x, &f) {
					name = "display.links." + f.Key[len("settings.display.name."):]
				}
			}
		}
		out = append(out, name)
	}
	return out
}
