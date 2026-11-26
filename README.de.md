# ADSBWatch

[English](README.md) · **Deutsch**

Live-ADS-B-Karte, Überflug-Protokoll und E-Mail-Alarme für deinen PiAware-/dump1090-Empfänger.

![Live-Karte und Flugzeugliste](docs/screenshots/map-de-aviation.png)

*Alle Screenshots zeigen simulierte Daten.* (Im Bild sind die Luftfahrt-Einheiten gewählt; voreingestellt ist metrisch.)

Dies ist die deutsche Kurzfassung. Ausführlich ist die [englische README](README.md).

## Funktionen

- **Live-Karte und Liste** aller empfangenen Flugzeuge im Browser, jede Sekunde aktualisiert, mit Spur, Höhenfarben,
  Entfernungsringen und Filtern.
- **Überflug-Protokoll:** Du legst eine Zone um dein Haus fest (Radius und Höhenbereich). Jeder Flug, der sie berührt,
  wird in einer lokalen SQLite-Datenbank gespeichert.
- **Suche, Detailansicht und CSV-Export** mit Flugspur, Höhenprofil und Wiedergabe.
- **Statistik:** Überflüge je Tag und Stunde, die tiefsten Überflüge, häufigste Flugzeugtypen und Betreiber.
- **E-Mail-Alarme** mit eigenen Regeln sowie Systemalarme, wenn Empfänger oder Datenbank nicht erreichbar sind.
- **Erkennung von Militär- und Behördenflügen** (eine bewusst großzügige Schätzung, Fehltreffer sind möglich).
- **Vier Sprachen** (Englisch, Deutsch, Französisch, Spanisch), **metrische, imperiale oder Luftfahrt-Einheiten**.
- **Eine einzige Programmdatei**, kein Datenbankserver, kein Cloud-Konto.

Der Flugzeugtyp stammt aus der Flugzeugdatenbank deines Empfängers. Kennzeichen, Typbeschreibung und Betreiber
erscheinen nur, wenn diese Datenbank sie liefert; die übliche PiAware-Datenbank kennt unter Umständen nur den Typ.

## Installation auf dem Raspberry Pi

Voraussetzung: Raspberry Pi 4 mit **64-Bit**-Raspberry-Pi-OS und ein Empfänger, der `aircraft.json` per HTTP
bereitstellt.

1. System prüfen, es muss `arm64` erscheinen:

   ```bash
   dpkg --print-architecture
   ```

2. `adsbwatch-pi-<version>.tar.gz` von der [Release-Seite](https://github.com/TomMuc1/ADSBWatch/releases) laden und auf
   den Pi kopieren.
3. Entpacken und installieren (als normaler Benutzer, mit `sudo`):

   ```bash
   tar xzf adsbwatch-pi-<version>.tar.gz
   cd adsbwatch-installer
   sudo bash install.sh
   ```

4. Die angezeigte Adresse (Port 8090) im Browser öffnen und unter **Einstellungen** Hausposition und Empfänger-Adresse
   prüfen. Läuft ADSBWatch nicht auf dem Empfänger selbst, trägst du dessen Adresse ein, zum Beispiel
   `http://192.168.1.10:8080/data/aircraft.json`.

**Update:** neues Paket entpacken und `sudo bash install.sh` erneut ausführen. Einstellungen und Daten bleiben erhalten.

**Deinstallieren:** `sudo bash install.sh --uninstall` (Einstellungen, Datenbank und Logs bleiben).

**Sicherheit:** Die Weboberfläche hat keine Anmeldung. Sie antwortet nur Geräten mit privaten Netzwerkadressen. Leite
ihren Port nicht ins Internet weiter. `~/ADSBWatch/config.json` enthält das Mail-Passwort im Klartext. Jeder im Heimnetz
kann auf der Einstellungsseite die Datenbanken herunterladen (aktuelle, Archive, Sicherungen; `config.json` nie).

## Beim Übersetzen helfen

Alle Texte stehen in [`internal/i18n/texts.tsv`](internal/i18n/texts.tsv). Französisch und Spanisch wurden noch nicht
von Muttersprachlern geprüft. Wie man eine Sprache ergänzt, steht in der [englischen README](README.md#help-translate).

## Lizenz

Freie Software unter **GPL-2.0-or-later**, siehe [`LICENSE`](LICENSE) und [`THIRD_PARTY.md`](THIRD_PARTY.md).
Flugzeugsymbole aus dump1090-fa, Karte mit Leaflet, Kartendaten © OpenStreetMap-Mitwirkende.

Entwickelt mit [Claude Code](https://claude.com/claude-code): geplant mit Claude Opus 5.5, programmiert überwiegend mit
Claude Sonnet 5.5, geprüft und getestet vom Maintainer.
