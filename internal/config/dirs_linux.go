package config

import (
	"os"
	"path/filepath"
)

// DefaultDir is ~/.config/adsbwatch (only used when started by hand; the
// systemd unit passes --config-dir).
func DefaultDir() (string, error) {
	d, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(d, "adsbwatch"), nil
}

// FileMode is the mode of config.json (it holds the mail password). On the Pi
// the group (the admin user) may read it so they can copy it as a backup.
const FileMode = 0o640
