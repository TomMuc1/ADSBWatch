package web

import (
	"os"
	"path/filepath"
	"strings"
)

// defaultVolumesDir is where a USB drive for the service must be mounted
// permanently (fstab); desktop automount under /media only exists after login.
const defaultVolumesDir = "/mnt"

// extraVolumes lists the data folder in the home of the installing user (set by the
// installer's systemd drop-in) or, failing that, the folder of the current database.
func extraVolumes(dbPath string) []volume {
	dir := os.Getenv("ADSBWATCH_DATA_DIR")
	if dir == "" && strings.HasPrefix(dbPath, "/home/") {
		dir = filepath.Dir(dbPath)
	}
	if dir == "" {
		return nil
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return nil
	}
	return []volume{{Name: "Datenordner im Home", Path: dir}}
}
