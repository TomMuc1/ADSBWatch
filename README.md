# ADSBWatch

Live ADS-B map, overflight log and e-mail alerts for your PiAware/dump1090-fa or readsb/tar1090 receiver.

![Live map and aircraft list](docs/screenshots/map.png)

*All screenshots show simulated data.*

**[Manual (PDF)](docs/MANUAL.pdf)** – the pages, every setting explained, installation, update and backup. The running
service shows the same manual at `http://<pi-address>:8090/manual.html`.

## Features

- **Live map and list** of all received aircraft in your browser, updated every second, with altitude colours, distance
  rings and filters. Select an aircraft to see its full track since first reception (up to 4 hours), coloured by
  altitude. Works on desktop, tablet and phone.
- **Overflight log:** define a zone around your location (radius up to 600 km and altitude range). Every flight that enters it is stored
  in a local SQLite database.
- **Search, detail view and CSV export:** find past overflights, see the track, the altitude profile and a replay.
- **Statistics** from the last 24 hours to everything recorded, compared with the period before where possible:
  overflights, different aircraft, government and military flights and alerts over time, time of day and weekday,
  altitude and distance, notable passes, most frequent types, operators and regulars.
- **Reception graphs:** messages and positions, aircraft, range, signal and noise, strong signals and more, from the
  last hour to everything recorded. With PiAware also temperature and CPU load of the receiver device and the CPU load
  of its decoder. A circle shows how far you receive in each direction.
- **Status page:** service, database and database files. On Linux also the Raspberry Pi ADSBWatch runs on: CPU,
  temperature, memory, network and SD card, each with its history.
- **E-mail alerts** with your own rules (distance, altitude, aircraft category, hex code, callsign, military or
  government, emergency squawk), plus system alerts when the receiver or the database is unreachable and an optional
  weekly summary. One switch turns all mails off. The alert log is
  sortable, shows 100 entries per page and lists the lowest altitude and closest distance of each overflight.
- **Backup and restore:** download all databases and the settings (without passwords) as one ZIP file, restore
  from it or clear the databases one by one. On the Raspberry Pi ADSBWatch also writes weekly backups (the last 4 are
  kept) and monthly backups (kept while there is room) to the hidden folder `~/.adsbwatch-backups`. These are on the
  same SD card, so the pages remind you after 30 days without a download.
- **Your own aircraft list (optional):** load a CSV file, from an address or from your computer, to fill in data your
  receiver does not send, such as the registration.
- **Military and government detection** based on callsigns, hex ranges, helicopter category and receiver data. It is a
  heuristic and deliberately generous, so expect some false hits.
- **Configurable display:** what the labels on the map show and which websites callsigns, registrations and hex codes
  link to.
- **Four languages** (English, German, French, Spanish), **metric, imperial or aviation units** and your own
  **time zone**.
- **Optional settings password**, so that other devices in your network can look but not change anything.
- **One static binary**, no database server, no cloud account. Easy on SD cards: the Raspberry Pi version writes to disk
  once an hour.

## Screenshots

| | |
|---|---|
| ![Overflight detail](docs/screenshots/detail.png) | ![Search](docs/screenshots/search.png) |
| Overflight detail with track, altitude profile and replay | Search with CSV export |
| ![Statistics](docs/screenshots/stats.png) | ![Settings](docs/screenshots/settings.png) |
| Statistics | Settings |
| ![Reception page](docs/screenshots/reception.png) | ![Status page](docs/screenshots/status.png) |
| Reception | Status page |

On tablet and phone:

| | |
|---|---|
| <img src="docs/screenshots/tablet.png" alt="Tablet" width="560"> | <img src="docs/screenshots/phone.png" alt="Phone" width="180"> |
| Tablet | Phone |

The aircraft type comes from your receiver's aircraft database. Registration, type description and operator, as seen in
the screenshots, appear only if that database provides them; a standard PiAware database may only know the type.
With readsb/tar1090, registration and type appear only if readsb runs with an aircraft database.

To fill the gaps you can load an aircraft list under **Settings → Databases → Aircraft list**: a CSV file, plain or gzip, up to
200 MB unpacked. Each line needs the hex code and a registration or a type; type description, operator, year and flags
are optional. Data from your receiver always takes priority, the list only fills empty fields. Military and
interesting flags from the list also count for the military and government detection. Clearing the list removes the
data it added. ADSBWatch does not ship any aircraft data; which list you load is up to you. The
[manual](docs/MANUAL.pdf) describes the accepted columns.

## Requirements

- A receiver that serves `aircraft.json` over HTTP: PiAware/dump1090-fa or readsb/tar1090 (or another decoder with a
  compatible file). ADSBWatch detects which one it is. It can run alongside a FlightAware, Flightradar24 or
  ADS-B Exchange feeder, as long as that setup uses PiAware/dump1090-fa or readsb/tar1090.
- To run ADSBWatch: a Raspberry Pi Zero, 2, 3 or 4 with Raspberry Pi OS (64-bit recommended on Pi 3 and 4, 32-bit works
  on all), or another arm64 or armhf Linux with systemd and `dpkg`. It can be
  the receiver itself or a separate computer in the same network.
- The map background is loaded from OpenStreetMap, so the browser needs internet access.

**Security:** out of the box the web interface has no login. It only answers clients from private network addresses. Do not forward its
port to the internet. Anyone in your network can open the settings page and there download all databases as a backup,
replace or delete them, unless you set a settings password there (optional; downloading a backup stays open). The backup
contains `config.json` without passwords; restoring one also changes the settings. Forgot the settings password?
Run `touch ~/ADSBWatch/reset-settings-password && sudo systemctl restart adsbwatchd` on the Pi.

## Install on a Raspberry Pi

1. Check the system. This must print `arm64` or `armhf`:

   ```bash
   dpkg --print-architecture
   ```

2. Download `adsbwatch-pi-<version>.tar.gz` from the [releases page](https://github.com/TomMuc1/ADSBWatch/releases) and
   copy it to the Pi.
3. Unpack and install (run as your normal user, with `sudo`):

   ```bash
   tar xzf adsbwatch-pi-<version>.tar.gz
   cd adsbwatch-installer
   sudo bash install.sh
   ```

4. Open the address printed by the installer (port 8090) in a browser.
5. In **Settings**, set your location, check the receiver address and, if you like, set up mail and alert rules.
   The default address `http://localhost:8080/data/aircraft.json` fits if ADSBWatch runs on the receiver itself.
   Otherwise use the receiver's address. Typical addresses are
   `http://192.168.1.10:8080/data/aircraft.json` (PiAware) and `http://192.168.1.10/tar1090/data/aircraft.json`
   (tar1090).

**Update:** unpack the new package and run `sudo bash install.sh` again. Settings and data are kept.

**Uninstall:** `sudo bash install.sh --uninstall` keeps settings, database and logs. `sudo bash install.sh --purge`
also deletes the data in `/var/lib/adsbwatch` and the logs, after asking. Your folders `~/ADSBWatch` (settings and
database) and `~/.adsbwatch-backups` (automatic backups) are never deleted automatically.

`~/ADSBWatch/config.json` contains your mail password in plain text. Do not share this file.

The package also contains a short manual (`MANUAL.pdf`) and notes on backups and logs
(`README.txt`). The installer also copies the manual to `~/ADSBWatch/MANUAL.pdf` and replaces it on
every update.

## Build from source

You need Go 1.20 (the last Go version that supports macOS 10.14). No cgo, no web build step.

```bash
make test       # go vet and all tests
make build-pi   # build/linux-arm64/adsbwatchd and build/linux-armhf/adsbwatchd
```

To try the interface without a receiver, replay the short sample recording (about one minute of anonymised data with
invented aircraft addresses and callsigns, played once) and open http://localhost:8090:

```bash
go run ./cmd/adsbwatchd serve --replay testdata/sample.ndjson
```

This uses your normal settings folder; add `--config-dir <folder>` to keep it separate. Set the location to
50.0 / 8.0 to match the sample. Because the sample has old timestamps, the page shows a clock offset notice.

`make pi VERSION=x.y.z` builds the Pi package. It needs Google Chrome on macOS to create the PDF manuals (set `CHROME`
to the path of another Chrome or Chromium binary).

## Help translate

All texts of the web interface and the mails are in one tab-separated file,
[`internal/i18n/texts.tsv`](internal/i18n/texts.tsv): one line per text, one column per language. French and Spanish
have not been checked by native speakers, so **corrections are very welcome**.

To add a language (example: Italian, `it`):

1. In `texts.tsv`, add a new **last** column with `it` in the header line and a translation in every line. Keep
   placeholders such as `{name}` and the line break marker `\n`. Use real TAB characters between columns.
2. In [`internal/i18n/i18n.go`](internal/i18n/i18n.go), add `"it"` at the end of `Langs` and `"it": "it-IT"` to
   `locales`.
3. In [`internal/web/static/settings.html`](internal/web/static/settings.html), add
   `<option value="it">Italiano</option>` to the language list.
4. Run `make test`. It lists every missing text and every placeholder that does not match the English one.

Plural texts have two forms (`.one` and `.other`). A language with other plural rules also needs a change in the
function `N` in `i18n.go` and in `internal/web/static/i18n.js`.

## Status

Version 1.0.0 is the first full release. Please [report problems as issues](https://github.com/TomMuc1/ADSBWatch/issues).

The repository also contains a macOS menu bar app (`menubar/`, `dmg/`). It is experimental, currently not maintained,
only in German and not part of the releases.

## License and credits

ADSBWatch is free software under the **GPL-2.0-or-later**, see [`LICENSE`](LICENSE) and
[`THIRD_PARTY.md`](THIRD_PARTY.md).

- Aircraft symbols from [dump1090-fa](https://github.com/flightaware/dump1090) (GPL).
- Map library [Leaflet](https://leafletjs.com) (BSD-2-Clause).
- SQLite through [modernc.org/sqlite](https://pkg.go.dev/modernc.org/sqlite).
- Map data © [OpenStreetMap](https://www.openstreetmap.org/copyright) contributors.

Built with [Claude Code](https://claude.com/claude-code): planned with Claude Opus 5.5, implemented mostly with
Claude Sonnet 5.5, reviewed and tested by the maintainer.
