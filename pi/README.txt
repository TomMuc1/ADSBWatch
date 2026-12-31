ADSBWatch on the Raspberry Pi
=============================

Requirement: Raspberry Pi (Zero, 2, 3, 4 or 5) with Raspberry Pi OS
(64-bit recommended from the Pi 3 on, 32-bit works too).
Check in a terminal:  dpkg --print-architecture   (must print "arm64" or "armhf")

1. Copy the package to the Pi
   - with a USB stick, or
   - from another computer:  scp adsbwatch_pi_<version>.tar.gz <user>@<pi-ip>:
     (enable SSH first: Raspberry Pi Configuration -> Interfaces -> SSH)

2. Install
   tar xzf adsbwatch_pi_<version>.tar.gz
   cd adsbwatch_installer
   sudo bash install.sh
   At the end the installer prints the address, e.g. http://192.168.1.10:8090

3. Open the web interface (from any computer or the Pi itself) and open Settings:
   set your location, the receiver URL, mail and alert rules.
   A receiver on the same Pi is found by the installer, which enters its address.
   Receiver: PiAware/dump1090-fa, readsb/tar1090 or dump1090-aw. Typical addresses:
     http://192.168.1.10:8080/data/aircraft.json     (PiAware)
     http://192.168.1.10/tar1090/data/aircraft.json  (tar1090)
   Use the receiver's IP address, or localhost if ADSBWatch runs on it.
   With readsb, registration and aircraft type appear only if readsb runs
   with an aircraft database.
   The Pi menu also has an "ADSBWatch" entry under "Internet".

The receiver dump1090-aw (optional)
   For an RTL-SDR stick in this Raspberry Pi, from the Pi 2 on. It comes with the
   package and is only installed when you click "Switch to dump1090-aw" under
   Settings -> Receiver. The previous receiver stays installed; you can switch
   back there at any time. It can also send what it receives to other computers:
   Settings -> Share data.

The page does not open
   Run "sudo bash install.sh" again. It repairs wrong permissions and missing
   folders, and shows the last messages if the service does not start.
   Settings and data are kept.

Manual
   The installer puts MANUAL.pdf into ~/ADSBWatch/ and replaces it on every
   update.

Update
   From version 2.1 on: Settings -> Version and update shows a new version and
   installs it with a click. The same in a terminal:
     sudo adsbwatchd update
   Or unpack the new package and run "sudo bash install.sh" again, which is also
   the way from versions before 2.1.
   Settings and data are kept. If the new version does not start and has not
   converted the databases, the one before comes back by itself.
   If ADSBWatch does not come back after an update:
     sudo adsbwatchd update --repair

   Once a day ADSBWatch loads a small file from github.com to look for a new
   version. GitHub sees your internet address, nothing else is sent. You can
   switch that off in the same place.

   Since version 0.9.0 the settings are stored in
   ~/ADSBWatch/config.json; older settings in /var/lib/adsbwatch/ are moved
   there automatically by the update (the old files go to /var/lib/adsbwatch/alt/).

Cleaning up
   The unpacked folder adsbwatch_installer is not needed after installation.
   An old folder ~/adsbwatch (small, from earlier packages) can be deleted.
   Do NOT delete the folder ~/ADSBWatch (settings and database).

Uninstall
   sudo bash install.sh --uninstall   (settings, database and logs are kept)
   sudo bash install.sh --purge       (also deletes the logs, the service user and
                                       /var/lib/adsbwatch, asks first)
   Both keep ~/ADSBWatch with your settings and databases. Only where ADSBWatch
   has been in use since before version 0.9.0, the database may still be in
   /var/lib/adsbwatch: --purge says so before it asks. To delete ~/ADSBWatch as
   well: sudo rm -r ~/ADSBWatch
   The receiver dump1090-aw stays installed if you use it. The installer prints
   the command to remove it.

Status and logs
   systemctl status adsbwatchd
   sudo journalctl -u adsbwatchd
   Log files: sudo ls /var/log/adsbwatch/   (only root may read them)
   Settings: ~/ADSBWatch/config.json
   Databases: folder, file names and sizes are shown under
   Settings -> Databases (new installation: ~/ADSBWatch/)

Without the internet
   After power-on the service waits up to two minutes for the time from the
   internet, then it starts anyway. The first times can be wrong then; as soon
   as the clock is set, everything goes on in the right time.

About writing to disk
   To spare the SD card, the service writes only once an hour and when the
   service is stopped or restarted. Opening Search, Statistics or the Alert log
   also starts a write, at most once a minute: a new overflight is found there
   after a few seconds, at the latest after about a minute. The link in an alert
   mail always finds its overflight.
   After a power failure up to one hour of data may be missing.

Backups
   Settings -> Databases -> "Download backup" saves all databases and the
   settings in one ZIP file on your computer. "Restore from backup" puts them
   back. The mail password and the settings password are never in the ZIP: after
   restoring on a new Pi, enter the first one again under Settings -> Mail, and
   set the second one under Settings -> Web interface.

   The dot at "Settings" in the menu shows when it is time for a new one: green
   for 30 days after a download, then yellow. Nothing is backed up on the SD
   card itself: that would not help if the card fails.

   Versions before 2.0 wrote backups into the hidden folder
   ~/.adsbwatch-backups. It is kept but no longer used. You can delete it:
     sudo rm -r ~/.adsbwatch-backups

   ~/ADSBWatch/config.json holds the settings including the mail password in
   plain text. Do not share it, do not put it into Git or cloud folders.

Data folder in your home directory
   The installer creates ~/ADSBWatch (owner: the service, group: your group,
   permissions 2770). Only this folder is visible to the service, the rest of
   your home directory is not. New installation: the database is stored there.
   Update: the previous database path is kept.
   A database on a USB drive must be under /mnt (not /media), see the manual.
   The folder is never deleted by --uninstall or --purge.
