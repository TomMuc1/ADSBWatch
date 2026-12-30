# Third-party components

ADSBWatch is distributed under the **GNU General Public License, version 2 or (at your option) any later
version** (GPL-2.0-or-later); the license text is in `LICENSE`. The reason is the aircraft symbols below:
they are taken from GPL software, so the whole program has to be GPL as well. Anyone who receives a binary
(DMG, Pi package) is entitled to the complete source code of that version.

| Component | Used for | License | Where |
|---|---|---|---|
| dump1090-fa (FlightAware), `public_html/markers.js` | aircraft map symbols (SVG paths) and the assignment type / category → symbol | GPL-2.0-or-later | `internal/web/static/icons.js` (source: https://github.com/flightaware/dump1090, commit 64abbd02db3d of 2020-08-03) |
| Leaflet 1.9.4 | map | BSD-2-Clause | `internal/web/static/vendor/` |
| mattn/go-sqlite3 v1.14.22 (bundles SQLite) | SQLite database (cgo) | MIT (go-sqlite3); SQLite itself is in the public domain | `go.mod` / `go.sum` |
| OpenStreetMap map tiles | map background (loaded from the tile server, not shipped) | ODbL data, attribution shown on the map | – |

Changes to the dump1090-fa material: the SVG paths are unchanged; the colour handling (fill by height,
dark outline), scaling and the lookup function were rewritten in JavaScript for ADSBWatch.
