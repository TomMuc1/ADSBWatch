package logx

import (
	"os"
	"path/filepath"
)

// DefaultDir is ~/Library/Logs/ADSBWatch.
func DefaultDir() (string, error) {
	h, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(h, "Library", "Logs", "ADSBWatch"), nil
}
