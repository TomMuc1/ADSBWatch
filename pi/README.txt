ADSBWatch on the Raspberry Pi
=============================

Requirement: Raspberry Pi Zero, 2, 3 or 4 with Raspberry Pi OS
(64-bit recommended on Pi 3 and 4, 32-bit works on all).
Check in a terminal:  dpkg --print-architecture   (must print "arm64" or "armhf")

1. Copy the package to the Pi
   - with a USB stick, or
   - from another computer:  scp adsbwatch-pi-<version>.tar.gz <user>@<pi-ip>:
     (enable SSH first: Raspberry Pi Configuration -> Interfaces -> SSH)

2. Install
   tar xzf adsbwatch-pi-<version>.tar.gz
   cd adsbwatch-installer
   sudo bash install.sh
   At the end the installer prints the address, e.g. http://192.168.1.10:8090

3. Open the web interface (from any computer or the Pi itself) and open Settings:
   set your location, the receiver URL, mail and alert rules.
   Receiver: PiAware/dump1090-fa or readsb/tar1090. Typical addresses:
     http://192.168.1.10:8080/data/aircraft.json     (PiAware)
     http://192.168.1.10/tar1090/data/aircraft.json  (tar1090)
   Use the receiver's IP address, or localhost if ADSBWatch runs on it.
   With readsb, registration and aircraft type appear only if readsb runs
   with an aircraft database.
   The Pi menu also has an "ADSBWatch" entry under "Internet".

Manual
   The installer puts MANUAL.pdf into ~/ADSBWatch/ and replaces it on every
   update.

Update
   Unpack the new package and run "sudo bash install.sh" again.
   Settings and data are kept. Since version 0.9.0 the settings are stored in
   ~/ADSBWatch/config.json; older settings in /var/lib/adsbwatch/ are moved
   there automatically by the update (the old files go to /var/lib/adsbwatch/alt/).

Cleaning up
   The unpacked folder adsbwatch-installer is not needed after installation.
   An old folder ~/adsbwatch (small, from earlier packages) can be deleted.
   Do NOT delete the folder ~/ADSBWatch (settings and database).

Uninstall
   sudo bash install.sh --uninstall   (settings, database and logs are kept)
   sudo bash install.sh --purge       (deletes everything, asks first)

Status and logs
   systemctl status adsbwatchd
   journalctl -u adsbwatchd
   Log files: /var/log/adsbwatch/
   Settings: ~/ADSBWatch/config.json
   Databases: folder, file names and sizes are shown under
   Settings -> Databases (new installation: ~/ADSBWatch/)

About writing to disk
   To spare the SD card, the service writes only once an hour and when the
   service is stopped or restarted. Opening Search, Detail, Statistics or the
   Alert log writes immediately before the page is shown.
   After a power failure up to one hour of data may be missing.

Backing up the data
   Settings -> Databases -> "Download backup" saves all databases in one ZIP
   file on your computer. "Restore from backup" puts them back. The settings
   are not in this file, see below.

Backing up the settings
   All settings (location, receiver, mail, alert rules) are in one file:
   ~/ADSBWatch/config.json. To back up, copy this file somewhere else,
   e.g. from another computer:
     scp <user>@<pi-ip>:ADSBWatch/config.json .
   WARNING: the file contains the mail password in plain text. Do not share it,
   do not put it into Git or cloud folders.

Restoring the settings
   Copy the saved config.json to ~/ADSBWatch/ (replace the existing file),
   then run "sudo bash install.sh" in the installer folder.
   The installer sets owner and permissions (0640) and restarts the service.

Data folder in your home directory
   The installer creates ~/ADSBWatch (owner: the service, group: your group,
   permissions 2770). Only this folder is visible to the service, the rest of
   your home directory is not. New installation: the database is stored there.
   Update: the previous database path is kept.
   This folder is never deleted by --uninstall or --purge.
