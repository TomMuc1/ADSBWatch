package config

// The settings in a backup (SPEC 8).

import (
	"encoding/json"
	"fmt"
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

// PrepareImport checks the config.json of a backup and returns what puts its settings into
// effect, which in turn returns how to take that back. Missing fields get their default.
// database.path, the mail password and the settings password stay as they are on this device.
func (s *Store) PrepareImport(b []byte) (func() (func() error, error), error) {
	fd := fileData{Config: Default()}
	if err := json.Unmarshal(b, &fd); err != nil {
		return nil, fmt.Errorf("not a valid JSON file: %v", err)
	}
	c := fd.Config
	if !hasField(b, "timezone") { // a backup from before the setting
		c.Timezone = legacyZone
	}
	c.Database.Path = s.Get().Database.Path
	if fd.LinksVersion < linksVersion {
		c.Display.Links = DefaultDisplay().Links
	}
	if p := c.Validate(); len(p) > 0 {
		return nil, p[0]
	}
	return func() (func() error, error) {
		old := s.Get()
		c.Database.Path = old.Database.Path
		if err := s.Update(c); err != nil {
			return nil, err
		}
		return func() error { return s.Update(old) }, nil
	}, nil
}
