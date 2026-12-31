# ADSBWatch

Live ADS-B map, overflight log and e-mail alerts for your PiAware/dump1090-fa, readsb/tar1090 or dump1090-aw receiver.

![Live map and aircraft list](docs/screenshots/map.png)

*All screenshots show simulated data.*

**[Manual (PDF)](docs/MANUAL.pdf)** – the pages, every setting explained, installation, update and backup. The running
service shows the same manual at `http://<pi-address>:8090/manual.html`.

## Features

- **Live map and list** of all received aircraft in your browser, updated every second, with altitude colours, distance
  rings and filters. Select an aircraft to see its full track since first reception (up to 4 hours), coloured by
  altitude. Works on desktop, tablet and phone.
- **Overflight log:** define a zone around your location (radius up to 600 km and altitude range). Every flight that enters it is stored
  in a local SQLite database. If you like, only the aircraft you name (callsign, type, hex code or registration) or only
  military, government, helicopters or emergencies.
- **Search, detail view and CSV export:** find past overflights, see the track, the altitude profile and a replay.
- **Statistics** from the last 24 hours to everything recorded, compared with the period before where possible:
  overflights, different aircraft, government and military flights and alerts over time, time of day and weekday,
  altitude and distance, notable passes, most frequent types, operators and regulars.
- **Reception graphs:** messages and positions, aircraft, range, signal and noise, strong signals and more, from the
  last hour to everything recorded. With PiAware also temperature and CPU load of the receiver device and the CPU load
  of its decoder. A circle shows how far you receive in each direction.
  Marks in the graphs show when you changed something, such as the antenna, and a note tells you when reception is clearly worse than usual.
- **Status page:** receiver (with the status lights of PiAware and Flightradar24, load and uptimes of the receiver
  device and lost radio data), service, database and database files. On Linux also the Raspberry Pi ADSBWatch runs on:
  CPU, temperature, memory, network and SD card, each with its history.
- **E-mail alerts** with your own rules (distance, altitude, aircraft category, callsign, type, hex code, registration,
  military or government, emergency squawk), plus system alerts when the receiver or the database is unreachable, free space
  runs short or a database is damaged, and an optional weekly summary. One switch turns all mails off. The alert log is
  sortable, shows 100 entries per page and lists the lowest altitude and closest distance of each overflight.
- **Updates in the browser:** the settings page shows when there is a new version and installs it with a click. Packages are
  signed, and a version that does not start is taken back if your databases are unchanged. Nothing is ever installed by itself.
- **Backup and restore:** download all databases and the settings (without passwords) as one ZIP file, restore
  all of it or only single files from it, or clear the databases one by one. A dot at “Settings” in the menu shows when the
  last download is more than 30 days ago.
- **Keeps an eye on the memory card:** an optional maximum size for the overflight database, a warning when free space runs
  short, and a monthly check of the databases for damage.
- **Brings its own receiver (optional):** [dump1090-aw](https://github.com/TomMuc1/dump1090-aw) for an RTL-SDR stick in the
  same Raspberry Pi (Pi 2 or newer). Install it, switch to it and back, and set its gain on the settings page. Your
  previous receiver stays installed, and feeders go on. It can also send what it receives to other computers, at home or over the internet.
- **Your own aircraft list (optional):** load a CSV file, from an address or from your computer, to fill in data your
  receiver does not send, such as the registration.
- **Military and government detection** based on callsigns, hex ranges, helicopter category and receiver data. It is a
  heuristic and deliberately generous, so expect some false hits.
- **Configurable display:** what the labels on the map show and which websites callsigns, registrations and hex codes
  link to.
- **Seven languages** (English, German, French, Spanish, Dutch, Italian, Portuguese (Brazil)), **metric, imperial or aviation units** and your own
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
With readsb/tar1090, registration and type appear only if readsb runs with an aircraft database. dump1090-aw sends neither.

To fill the gaps you can load an aircraft list under **Settings → Databases → Aircraft list**: a CSV file, plain or gzip, up to
200 MB unpacked. Each line needs the hex code and a registration or a type; type description, operator, year and flags
are optional. Data from your receiver always takes priority, the list only fills empty fields. Military and
interesting flags from the list also count for the military and government detection. Clearing the list removes the
data it added. ADSBWatch does not ship any aircraft data; which list you load is up to you. The
[manual](docs/MANUAL.pdf) describes the accepted columns.

## Requirements

- A receiver that serves `aircraft.json` over HTTP: PiAware/dump1090-fa, readsb/tar1090 or dump1090-aw (or another decoder with a
  compatible file). If you only have an RTL-SDR stick in the Pi, you can install dump1090-aw from the settings page. ADSBWatch detects which one it is. It can run alongside a FlightAware, Flightradar24 or
  ADS-B Exchange feeder, as long as that setup uses PiAware/dump1090-fa, readsb/tar1090 or dump1090-aw.
- To run ADSBWatch: a Raspberry Pi (Zero, 2, 3, 4 or 5) with Raspberry Pi OS (64-bit recommended from the Pi 3 on, 32-bit works
  too), or another arm64 or armhf Linux with systemd and `dpkg`. It can be
  the receiver itself or a separate computer in the same network.
- The map background is loaded from OpenStreetMap, so the browser needs internet access.

**Security:** out of the box the web interface has no login. It only answers clients from private network addresses. Do not forward its
port to the internet. Anyone in your network can open the settings page and there download all databases as a backup,
replace or delete them, or start an update, unless you set a settings password there (optional; downloading a backup stays open). The backup
contains `config.json` without passwords; restoring one also changes the settings. Forgot the settings password?
Run `touch ~/ADSBWatch/reset_settings_password && sudo systemctl restart adsbwatchd` on the Pi.

## Install on a Raspberry Pi

1. Check the system. This must print `arm64` or `armhf`:

   ```bash
   dpkg --print-architecture
   ```

2. Download `adsbwatch_pi_<version>.tar.gz` from the [releases page](https://github.com/TomMuc1/ADSBWatch/releases) and
   copy it to the Pi.
3. Unpack and install (run as your normal user, with `sudo`):

   ```bash
   tar xzf adsbwatch_pi_<version>.tar.gz
   cd adsbwatch_installer
   sudo bash install.sh
   ```

4. Open the address printed by the installer (port 8090) in a browser.
5. In **Settings**, set your location, check the receiver address and, if you like, set up mail and alert rules.
   The installer enters the address of a receiver on the same Pi by itself.
   Otherwise use the receiver's address. Typical addresses are
   `http://192.168.1.10:8080/data/aircraft.json` (PiAware) and `http://192.168.1.10/tar1090/data/aircraft.json`
   (tar1090).

**Update:** from version 2.1 on, click **Update** under **Settings → Version and update**, or run `sudo adsbwatchd update` in a terminal.
From an older version, unpack the new package and run `sudo bash install.sh` again. Settings and data are kept either way.
If ADSBWatch does not come back after an update, `sudo adsbwatchd update --repair` installs the newest version again.

**Looking for new versions:** once a day ADSBWatch loads one small file from github.com. GitHub sees your internet address, nothing else is
sent. You can switch this off in the same place.

**The page does not open?** Unpack the package again and run `sudo bash install.sh`; it repairs wrong permissions and missing folders. The
[manual](docs/MANUAL.pdf) says what else to check.

**Uninstall:** `sudo bash install.sh --uninstall` keeps settings, database and logs. `sudo bash install.sh --purge`
also deletes `/var/lib/adsbwatch` (used by versions before 0.9), the logs and the service user, after asking. Your folders
`~/ADSBWatch` (settings and databases) and `~/.adsbwatch-backups` (backups written by versions before 2.0) are never deleted
automatically. On installations from before 0.9, `--purge` warns if the
database in use is still in `/var/lib/adsbwatch`. If dump1090-aw is installed, it stays; the installer prints the command to remove it.

**Logs:** `sudo journalctl -u adsbwatchd`, or the files in `/var/log/adsbwatch/` (only root may read them, so use `sudo`).

**New overflights in the search:** ADSBWatch writes to the card once an hour. Opening Search, Statistics or Alerts starts a write, too, at most
once a minute, so a new overflight appears after a few seconds, at the latest after about a minute.

`~/ADSBWatch/config.json` contains your mail password in plain text. Do not share this file.

The package also contains the manual (`MANUAL.pdf`) and notes on backups and logs
(`README.txt`). The installer also copies the manual to `~/ADSBWatch/MANUAL.pdf` and replaces it on
every update.

## Build from source

You need Go 1.27 (on a Mac: macOS 13 or later) and a C compiler, because SQLite is linked in through
cgo. The Raspberry Pi programs are cross-built with [zig](https://ziglang.org) 0.17.1 as the C compiler, expected in
`.toolchain/zig` (on Apple Silicon `.toolchain/zig_arm64`). No web build step.

```bash
make test       # go vet and all tests
make build_pi   # build/linux-arm64/adsbwatchd and build/linux-armhf/adsbwatchd
```

To try the interface without a receiver, replay the short sample recording (about one minute of anonymised data with
invented aircraft addresses and callsigns, played once) and open http://localhost:8090:

```bash
go run ./cmd/adsbwatchd serve --replay testdata/sample.ndjson
```

This uses your normal settings folder; add `--config_dir <folder>` to keep it separate. Set the location to
50.0 / 8.0 to match the sample. Because the sample has old timestamps, the page shows a clock offset notice.

`make pi VERSION=x.y.z` builds the Pi package. It needs the package
`dump1090-aw-pi-<version>.tar.gz` ([releases](https://github.com/TomMuc1/dump1090-aw/releases)) in `../adsb_receiver/dist/` and
Google Chrome on macOS to create the PDF manuals (set `CHROME`
to the path of another Chrome or Chromium binary). Without our signing keys the package comes without `update.json`; install it by hand.

## Status

See the [releases](https://github.com/TomMuc1/ADSBWatch/releases) for what
is new. Please [report problems as issues](https://github.com/TomMuc1/ADSBWatch/issues).

## License and credits

ADSBWatch is free software under the **GPL-2.0-or-later**, see [`LICENSE`](LICENSE) and
[`THIRD_PARTY.md`](THIRD_PARTY.md).

- Aircraft symbols from [dump1090-fa](https://github.com/flightaware/dump1090) (GPL).
- Map library [Leaflet](https://leafletjs.com) (BSD-2-Clause).
- SQLite through [mattn/go-sqlite3](https://github.com/mattn/go-sqlite3).
- Map data © [OpenStreetMap](https://www.openstreetmap.org/copyright) contributors.

Built with [Claude Code](https://claude.com/claude-code): planned and implemented with several Claude models, reviewed and tested by the maintainer.
