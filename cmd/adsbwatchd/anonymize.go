package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"adsbwatch/internal/record"
)

// parseCenter reads a place given as "lat,lon".
func parseCenter(s string) (lat, lon float64, err error) {
	parts := strings.Split(s, ",")
	if len(parts) == 2 {
		var errLat, errLon error
		lat, errLat = strconv.ParseFloat(strings.TrimSpace(parts[0]), 64)
		lon, errLon = strconv.ParseFloat(strings.TrimSpace(parts[1]), 64)
		if errLat == nil && errLon == nil && lat >= -90 && lat <= 90 && lon >= -180 && lon <= 180 {
			return lat, lon, nil
		}
	}
	return 0, 0, fmt.Errorf("invalid place %q, expected lat,lon in degrees", s)
}

func cmdAnonymize(args []string) error {
	fs := flag.NewFlagSet("anonymize", flag.ExitOnError)
	in := fs.String("in", "", "recording to read (.ndjson)")
	out := fs.String("out", "", "anonymized recording to write (must not exist yet)")
	minutes := fs.Float64("minutes", 10, "keep only the first minutes (0 = everything)")
	center := fs.String("center", "50.0,8.0", "new center of all positions, lat,lon")
	radius := fs.Float64("radius_km", 0, "drop aircraft farther than this from the center (0 = keep all)")
	fs.Parse(args)
	if *in == "" || *out == "" {
		return errors.New("--in and --out are required")
	}
	lat, lon, err := parseCenter(*center)
	if err != nil {
		return err
	}
	src, err := os.Open(*in)
	if err != nil {
		return err
	}
	es, err := record.Read(src)
	src.Close()
	if err != nil {
		return fmt.Errorf("%s: %w", *in, err)
	}
	// O_EXCL: never overwrite a recording, least of all the input file.
	dst, err := os.OpenFile(*out, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	n, err := record.Anonymize(es, dst, record.AnonymizeOptions{
		Duration:  time.Duration(*minutes * float64(time.Minute)),
		CenterLat: lat, CenterLon: lon, RadiusKm: *radius,
	})
	if cerr := dst.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(*out)
		return err
	}
	fmt.Printf("%d polls written to %s\n", n, *out)
	return nil
}
