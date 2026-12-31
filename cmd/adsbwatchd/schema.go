package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"adsbwatch/internal/acdb"
	"adsbwatch/internal/config"
	"adsbwatch/internal/reflist"
	"adsbwatch/internal/sqlitedrv"
	"adsbwatch/internal/store"
)

type database struct {
	name  string // always this, whatever the file of the overflights is called
	known int    // schema version this program creates
	path  string
}

var databases = []database{
	{name: config.DBFileName, known: store.SchemaVersion()},
	{name: store.MetricsFileName, known: store.MetricsSchemaVersion()},
	{name: acdb.FileName, known: acdb.SchemaVersion()},
	{name: reflist.FileName, known: reflist.SchemaVersion()},
}

// schemas returns the schema versions this program creates.
func schemas() map[string]int {
	m := map[string]int{}
	for _, d := range databases {
		m[d.name] = d.known
	}
	return m
}

// cmdSchema prints the schema version of each database, one line each: those this program creates, or with
// --config_dir those the files of an installation have, "-" for one that is not there. The installer compares them
// before and after the start of a new version: only if they are the same, the version before can use the files
// (pi/install.sh). Nothing is created or changed.
func cmdSchema(args []string, out io.Writer) error {
	fl := flag.NewFlagSet("schema", flag.ExitOnError)
	dir := fl.String("config_dir", "", "folder with config.json: show the versions of its databases")
	fl.Parse(args)
	dbs := slices.Clone(databases)
	if *dir != "" {
		path, err := config.ReadDBPath(*dir)
		if err != nil {
			return err
		}
		folder := filepath.Dir(path)
		dbs[0].path, dbs[1].path = path, store.MetricsPath(path)
		dbs[2].path, dbs[3].path = filepath.Join(folder, acdb.FileName), filepath.Join(folder, reflist.FileName)
	}
	for _, d := range dbs {
		v := fmt.Sprint(d.known)
		if d.path != "" {
			if _, err := os.Stat(d.path); errors.Is(err, fs.ErrNotExist) {
				v = "-"
			} else if n, err := sqlitedrv.UserVersion(d.path); err != nil {
				return fmt.Errorf("%s: %w", d.path, err)
			} else {
				v = fmt.Sprint(n)
			}
		}
		fmt.Fprintln(out, d.name, v)
	}
	return nil
}
