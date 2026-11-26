ADSBWatch – Installation on the Mac mini
========================================

1. Install
   - Drag ADSBWatch.app into the "Applications" folder (link next to it in the window).
   - Then eject the disk image.

2. First start (the app is only signed "ad hoc")
   - In the "Applications" folder, RIGHT-CLICK ADSBWatch -> "Open",
     then choose "Open" again in the dialog. This is only needed the first time.
   - An airplane icon appears in the menu bar at the top.

3. Set up the background service
   - On first start the app asks "Set up background service?" -> "Set up".
   - Enter the Mac's administrator password (asked by macOS itself, not by the app).
   - The settings page then opens in the browser: enter home position,
     ground elevation, mail and database path.
   - From now on the service starts by itself after every restart, even without login.

4. Menu (airplane icon)
   - Green = running, yellow = warning (receiver offline / database), grey = service not reachable.
   - Open web interface, service autostart on/off,
     restart service, start icon at login, show logs in Finder,
     uninstall (settings and database are kept), quit.
   - "Quit" only quits the icon, not the service.

5. Keep the Mac mini permanently ready
   - System Preferences -> Energy Saver: set computer sleep to "Never",
     enable "Start up automatically after a power failure".

6. Update
   - Drag the new ADSBWatch.app over the old one in "Applications" (replace) and start it.
     The app detects the new version and restarts the service (administrator password only then).

Web interface on the home network: http://192.168.1.10:8090
Logs: ~/Library/Logs/ADSBWatch/
Settings: ~/Library/Application Support/ADSBWatch/
