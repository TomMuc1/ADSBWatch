package logx

import (
	"os"
	"path/filepath"
)

// DefaultDir is ~/.local/state/adsbwatch/logs (only used when started by hand;
// the systemd unit passes --log-dir).
func DefaultDir() (string, error) {
	h, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(h, ".local", "state", "adsbwatch", "logs"), nil
}
