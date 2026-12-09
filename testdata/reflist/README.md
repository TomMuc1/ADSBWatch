# Test data for the aircraft list parser

All invented: hex from `f00…`, registrations `XX-…`, made-up operators.

**Counting:** "read" = data lines without header and blank lines; "accepted" = valid lines (duplicates included);
"skipped" = invalid lines; "entries" = distinct hex addresses.

| File | read | accepted | skipped | entries | Result |
|---|---|---|---|---|---|
| `tar1090.csv` | 15 | 14 | 1 | 14 | ok |
| `tar1090.csv.gz` | 15 | 14 | 1 | 14 | ok, same as unpacked |
| `opensky.csv` | 10 | 8 | 2 | 8 | ok |
| `opensky-2025.csv` | 6 | 5 | 1 | 5 | ok |
| `plane-alert.csv` | 9 | 8 | 1 | 8 | ok |
| `bom-semicolon.csv` | 9 | 9 | 0 | 9 | ok |
| `duplicates.csv` | 11 | 10 | 1 | 5 | ok |
| `broken-some.csv` | 20 | 13 | 7 | 13 | ok |
| `broken-most.csv` | 10 | 4 | 6 | – | abort: more than half invalid |
| `no-hex.csv` | – | 0 | – | – | abort: no hex column |
| `not-csv.png` | – | 0 | – | – | abort: no valid line |
| `adsbx.json` | – | 0 | – | – | abort: no valid line |

For the last three the counters do not matter; the parser may report a more precise abort reason.
Without a hex column, `no-hex.csv` counts as a file without header in which no line has a valid hex address.
To rebuild `tar1090.csv.gz`: `gzip -n -9 -c tar1090.csv > tar1090.csv.gz`.

## Details

**`tar1090.csv`** (no header, `;`, partly with a trailing `;`): only `f0000e` is skipped (no registration and no type).
Flags (military, interesting, pia, ladd): `f00003` "10" → military only; `f00004` "01" → interesting only; `f00005`
"0010" → pia only; `f00006` "0001" → ladd only; `f00007` "1100" → military and interesting; `f00008` "1" → military
only; `f00009` empty → none. `f0000b` has only the type, `f0000d` only two columns, `f0000f` the operator
`Example; Charter`. Hex addresses are stored in lower case (`F00002` → `f00002`).

**`opensky.csv`**: `typecode` is the type, `model` the description, `icaoaircrafttype` is ignored. Operators:
`f00101` `Example Air`, `f00102` `Sample Leasing, Ltd.` (from `owner`), `f00108` `Test Owner`. `f00103`: description
`172S "Skyhawk"`, operator `Demo "Flying" Club`. Year built: `f00101` 2009 (from a date), `f00102` 2012, `f00106`
empty (1899). Skipped: `f00104` (no registration and no type) and the line without hex.

**`opensky-2025.csv`** (current OpenSky export: values quoted with `'`, a `'` inside a value doubled, some values
unquoted): `f00601` operator `Example Air` (not the owner), year 2011. `f00602` description `777-300(ER)` (leading
space removed), operator `Sample Leasing, Llc` from `owner` (comma inside quotes). `f00603` description `Van's RV-7`,
operator `Women's Flying Club`. `f00604` description `"Pro` (stray `"` kept as text). `f00605` skipped (no
registration and no type). `f00606` only the type `E190`.

**`plane-alert.csv`**: type from `$ICAO Type`; `$Type`, `#CMPG`, `$Tag 1`, `#Link` are ignored, the description stays
empty. `f00202` (`Y`, `n`) → military only, type `P8`; `f00204` (`0,1,1,0`) → interesting and pia; `f00205` →
interesting and ladd; `f00206` → military only; `f00207` (`maybe` counts as no) → interesting and ladd; `f00209`
without flags. Skipped: `f00208`.

**`bom-semicolon.csv`** (BOM, mixed capitalisation, column `Comment` ignored): `f00301` → `XX-DAA`, `A320`.
`f00305`: surrounding spaces removed, `XX-DAE`, `C25A`, `Cessna Citation`, `Test Holding`. `f00306` operator
`Demo "Quoted" Air`; `f00307` description `Embraer; 175`; `f00308` umlauts are kept. military: `f00301`, `f00303`,
`f00307`, `f00309`.

**`duplicates.csv`**: the skipped line is the `f00402` line with only the year (the requirement applies per line).

| Hex | Registration | Type | Description | Operator | Year | military | interesting |
|---|---|---|---|---|---|---|---|
| `f00401` | XX-EAA | A320 | Airbus A320 | Example Air | 2015 | yes | yes |
| `f00402` | XX-EAB | C172 | Cessna 172 | – | – | no | no |
| `f00403` | XX-EAC | PC12 | Pilatus PC-12 | Sample Airways | 2018 | no | no |
| `f00404` | XX-EAD | DH8D | – | First Operator | – | no | no |
| `f00405` | XX-EAE | E190 | – | – | – | no | no |

**`broken-some.csv`**: skipped are `f0050` (5 characters), `f005030` (7), `f0050g`, `~f0050`, `f00506` (one column
only), `f00507` (description only), `f00508` (registration with a space and type `A380X`, both invalid).
Accepted with a field cleared: `f00509` type; `f0050a` registration; `f0050b` (1899), `f0050c` (9999), `f0050d`
(`20x0`) year; `f00511` type (`B`) and year (`2000-13-45`, not a date).
`f0050e`: description `tab here` (a tab is white space), operator `Example Air` (control character removed), year 1900.
`f0050f`: operator cut to 80 characters (three times `Example Long Operator Name`). `f00510` has only two columns.
