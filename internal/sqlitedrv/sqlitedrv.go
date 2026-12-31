// Package sqlitedrv registers the database/sql driver "sqlite" on top of the C
// SQLite driver mattn/go-sqlite3. It keeps the DSN convention of the former pure-Go
// driver: every `_pragma=name(value)` parameter is executed as `PRAGMA name(value)`
// on each new connection and removed from the DSN before it reaches SQLite.
package sqlitedrv

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"net/url"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/mattn/go-sqlite3"

	"adsbwatch/internal/i18n"
)

// Damaged reports whether err says that the file itself is damaged, not that it is locked or missing.
func Damaged(err error) bool {
	var e sqlite3.Error
	return errors.As(err, &e) && (e.Code == sqlite3.ErrCorrupt || e.Code == sqlite3.ErrNotADB)
}

// ErrFull: a database is not opened for writing because the disk is full.
var ErrFull = i18n.E("err.db.full")

// Full reports whether err says that there is no room left on the disk.
func Full(err error) bool {
	if errors.Is(err, ErrFull) || errors.Is(err, syscall.ENOSPC) {
		return true
	}
	var e sqlite3.Error
	return errors.As(err, &e) && (e.Code == sqlite3.ErrFull || e.SystemErrno == syscall.ENOSPC)
}

// openRoom is what SQLite needs at least to open a database for writing.
const openRoom = 8 << 20

// Space returns the space available in a folder to this user, and the size of its partition.
func Space(dir string) (free, total uint64, err error) {
	var fs syscall.Statfs_t
	if err := syscall.Statfs(dir, &fs); err != nil {
		return 0, 0, err
	}
	return uint64(fs.Bavail) * uint64(fs.Bsize), uint64(fs.Blocks) * uint64(fs.Bsize), nil
}

// FreeIn reports the space available in a folder (replaceable in tests).
var FreeIn = func(dir string) (uint64, error) {
	free, _, err := Space(dir)
	return free, err
}

// CheckRoom returns ErrFull if the database at path cannot be opened for writing for lack of space. SQLite maps
// the index of its log into memory; without room on the disk for it the process would die (SIGBUS).
func CheckRoom(path string) error {
	if n, err := FreeIn(filepath.Dir(path)); err == nil && n < openRoom {
		return ErrFull
	}
	return nil
}

func init() { sql.Register("sqlite", &drv{}) }

// Copy makes a consistent copy of the database at path in the new file dst (VACUUM INTO). It reads over a
// connection of its own, so that the service goes on with the file meanwhile; the end of ctx stops it at once. The
// copy is not synced: it is deleted after the download, and forcing it onto a slow card at the end cannot be
// interrupted and holds up all other writing.
func Copy(ctx context.Context, path, dst string) error {
	db, err := sql.Open("sqlite", "file:"+EscapePath(path)+"?mode=ro&_pragma=busy_timeout(5000)&_pragma=synchronous(0)")
	if err != nil {
		return err
	}
	defer db.Close()
	_, err = db.ExecContext(ctx, `VACUUM INTO ?`, dst)
	return err
}

// UserVersion returns the schema version of the database at path, which is only read.
func UserVersion(path string) (v int, err error) {
	db, err := sql.Open("sqlite", "file:"+EscapePath(path)+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return 0, err
	}
	defer db.Close()
	err = db.QueryRow(`PRAGMA user_version`).Scan(&v)
	return v, err
}

// EscapePath makes a path usable in a "file:" address.
func EscapePath(path string) string {
	return strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23").Replace(path)
}

type drv struct{ base sqlite3.SQLiteDriver }

func (d *drv) Open(dsn string) (driver.Conn, error) {
	clean, pragmas := split(dsn)
	c, err := d.base.Open(clean)
	if err != nil {
		return nil, err
	}
	ex := c.(driver.Execer) //nolint:staticcheck // SQLiteConn implements it
	for _, p := range pragmas {
		if _, err := ex.Exec("PRAGMA "+p, nil); err != nil {
			c.Close()
			return nil, err
		}
	}
	return newConn(c.(*sqlite3.SQLiteConn)), nil
}

// split removes the _pragma parameters from the DSN query (the rest stays byte for
// byte as given) and returns them in order.
func split(dsn string) (string, []string) {
	i := strings.IndexByte(dsn, '?')
	if i < 0 {
		return dsn, nil
	}
	var keep, pragmas []string
	for _, kv := range strings.Split(dsn[i+1:], "&") {
		if v, ok := strings.CutPrefix(kv, "_pragma="); ok {
			if u, err := url.QueryUnescape(v); err == nil {
				v = u
			}
			pragmas = append(pragmas, v)
		} else if kv != "" {
			keep = append(keep, kv)
		}
	}
	if len(keep) == 0 {
		return dsn[:i], pragmas
	}
	return dsn[:i+1] + strings.Join(keep, "&"), pragmas
}
