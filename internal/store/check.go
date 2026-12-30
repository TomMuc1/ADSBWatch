package store

import (
	"context"
	"database/sql"

	"adsbwatch/internal/sqlitedrv"
)

// CheckFile looks for damage in the database at path (SPEC 8): the structure of all pages, over a read-only
// connection of its own, so that the service goes on meanwhile. damage is what SQLite says about the
// first fault, "" if there is none. Everything else that goes wrong (the file is missing or locked, ctx ended) is
// an error and says nothing about the file.
func CheckFile(ctx context.Context, path string) (damage string, err error) {
	db, err := sql.Open("sqlite", "file:"+sqlitedrv.EscapePath(path)+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return "", err
	}
	defer db.Close()
	var text string
	if err := db.QueryRowContext(ctx, `PRAGMA quick_check(1)`).Scan(&text); err != nil {
		if ctx.Err() == nil && sqlitedrv.Damaged(err) {
			return err.Error(), nil
		}
		return "", err
	}
	if text == "ok" {
		return "", nil
	}
	return text, nil
}
