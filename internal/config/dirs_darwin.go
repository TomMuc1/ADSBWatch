package config

import (
	"os"
	"path/filepath"
)

// DefaultDir is ~/Library/Application Support/ADSBWatch.
func DefaultDir() (string, error) {
	h, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(h, "Library", "Application Support", "ADSBWatch"), nil
}

// FileMode is the mode of config.json (it holds the mail password).
const FileMode = 0o600
