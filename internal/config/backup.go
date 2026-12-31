package config

// The settings in a backup (SPEC 8).

import (
	"encoding/json"
	"errors"

	"adsbwatch/internal/i18n"
)

// Export returns the current settings in the format of config.json, with an empty mail
// password: the password is never part of a backup.
func (s *Store) Export() ([]byte, error) {
	b, err := json.MarshalIndent(struct {
		Config
		LinksVersion int    `json:"links_version"`
		MailPassword string `json:"mail_password"`
	}{Config: s.Get(), LinksVersion: linksVersion}, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// JSONError says in words why settings cannot be read.
func JSONError(err error) error {
	var t *json.UnmarshalTypeError
	if errors.As(err, &t) && t.Field != "" {
		return i18n.E("err.cfg.type", "field", t.Field)
	}
	return i18n.E("err.cfg.not_json")
}

// Import checks the config.json of a backup and returns the file that puts its settings into effect. Missing
// fields get their default. The path and the size limit of the database, the port, the own names, the mail password and the
// settings password stay as they are on this device, the mail password only for the same account: a limit from the backup could delete overflights, its port
// may be taken here, and the service would not start any more. The targets of the receiver are switched off:
// two devices would send to them otherwise. Switches that are newer than the backup stay as they are, too.
func (s *Store) Import(b []byte) ([]byte, error) {
	b = TrimBOM(b)
	fd := fileData{Config: Default()}
	if err := json.Unmarshal(b, &fd); err != nil {
		return nil, JSONError(err)
	}
	c := fd.Config
	if !hasField(b, "timezone") { // a backup from before the setting
		c.Timezone = legacyZone
	}
	if fd.LinksVersion < linksVersion {
		c.Display.Links = DefaultDisplay().Links
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	c.Database, c.Web = s.cur.Database, s.cur.Web
	if !hasField(b, "update", "daily") {
		c.Update.Daily = s.cur.Update.Daily
	}
	if !hasField(b, "alarm", "reception") {
		c.Alarm.Reception = s.cur.Alarm.Reception
	}
	if !hasField(b, "alarm", "reception_mail") {
		c.Alarm.ReceptionMail = s.cur.Alarm.ReceptionMail
	}
	switch {
	case !hasField(b, "push"): // a backup from before the setting
		c.Push = s.cur.Push
	case len(c.Push) == 0 && s.cur.Push == nil: // none there, never used here: targets entered by hand stay
		c.Push = nil
	case c.Push == nil:
		c.Push = []PushTarget{} // so that the receiver of this device hears of it
	default:
		for i := range c.Push {
			c.Push[i].Enabled = false
		}
	}
	if p := c.Validate(); len(p) > 0 {
		return nil, p[0]
	}
	data := s.data(c)
	if !c.Mail.SameAccount(s.cur.Mail) { // the password of this device is not for another server
		data.MailPassword = ""
	}
	out, err := json.MarshalIndent(data, "", "  ")
	return append(out, '\n'), err
}
