// ADSBWatch menu bar app (SPEC 10). AppKit only, deployment target macOS 10.14.
// Status icon, status line, open web UI, background service setup, quit.
import AppKit

// MARK: - Service API

struct ServiceStatus: Decodable {
    let version: String?
    struct DB: Decodable {
        let ok: Bool
        let buffered: Int?
    }
    let online: Bool
    let aircraft: Int
    let in_zone: Int?
    let db: DB?
}

enum Health {
    case running      // green
    case warning      // yellow
    case off          // gray: service not reachable
}

/// Reads the web port from the service settings (default 8090).
func configuredPort() -> Int {
    let url = FileManager.default.homeDirectoryForCurrentUser
        .appendingPathComponent("Library/Application Support/ADSBWatch/config.json")
    guard let data = try? Data(contentsOf: url),
          let obj = try? JSONSerialization.jsonObject(with: data) as? [String: Any],
          let web = obj["web"] as? [String: Any],
          let port = web["port"] as? Int, port > 0 else { return 8090 }
    return port
}

// MARK: - Icon

/// Draws a small aircraft (pointing up) in the given color; not a template image,
/// because the color carries the status.
func planeImage(color: NSColor) -> NSImage {
    let size = NSSize(width: 18, height: 18)
    let img = NSImage(size: size, flipped: false) { _ in
        let p = NSBezierPath()
        // Fuselage + wings + tail in an 18x18 box.
        p.move(to: NSPoint(x: 9, y: 17))
        p.curve(to: NSPoint(x: 10.2, y: 14.5), controlPoint1: NSPoint(x: 9.8, y: 17), controlPoint2: NSPoint(x: 10.2, y: 15.8))
        p.line(to: NSPoint(x: 10.2, y: 11))
        p.line(to: NSPoint(x: 17, y: 7.5))
        p.line(to: NSPoint(x: 17, y: 5.8))
        p.line(to: NSPoint(x: 10.2, y: 7.8))
        p.line(to: NSPoint(x: 10.0, y: 3.6))
        p.line(to: NSPoint(x: 12.4, y: 2))
        p.line(to: NSPoint(x: 12.4, y: 0.8))
        p.line(to: NSPoint(x: 9, y: 1.6))
        p.line(to: NSPoint(x: 5.6, y: 0.8))
        p.line(to: NSPoint(x: 5.6, y: 2))
        p.line(to: NSPoint(x: 8.0, y: 3.6))
        p.line(to: NSPoint(x: 7.8, y: 7.8))
        p.line(to: NSPoint(x: 1, y: 5.8))
        p.line(to: NSPoint(x: 1, y: 7.5))
        p.line(to: NSPoint(x: 7.8, y: 11))
        p.line(to: NSPoint(x: 7.8, y: 14.5))
        p.curve(to: NSPoint(x: 9, y: 17), controlPoint1: NSPoint(x: 7.8, y: 15.8), controlPoint2: NSPoint(x: 8.2, y: 17))
        p.close()
        color.setFill()
        p.fill()
        return true
    }
    img.isTemplate = false
    return img
}

// MARK: - App

final class AppDelegate: NSObject, NSApplicationDelegate {
    private let item = NSStatusBar.system.statusItem(withLength: NSStatusItem.squareLength)
    private let menu = NSMenu()
    private let statusLine = NSMenuItem(title: "Starte …", action: nil, keyEquivalent: "")
    private let openItem = NSMenuItem(title: "Weboberfläche öffnen", action: #selector(openWeb), keyEquivalent: "")
    private let autostartItem = NSMenuItem(title: "Autostart des Dienstes", action: #selector(toggleAutostart), keyEquivalent: "")
    private let restartItem = NSMenuItem(title: "Dienst neu starten", action: #selector(restartService), keyEquivalent: "")
    private let loginItem = NSMenuItem(title: "Menüleisten-Symbol bei Anmeldung starten", action: #selector(toggleLogin), keyEquivalent: "")
    private let uninstallItem = NSMenuItem(title: "Deinstallieren …", action: #selector(uninstall), keyEquivalent: "")
    private var versionChecked = false
    private let logsItem = NSMenuItem(title: "Logs im Finder zeigen", action: #selector(showLogs), keyEquivalent: "")
    private var busy = false
    private let quitItem = NSMenuItem(title: "Beenden", action: #selector(quit), keyEquivalent: "q")
    private var timer: Timer?
    private var reachable = false
    private var inFlight = false
    private let session: URLSession = {
        let c = URLSessionConfiguration.ephemeral
        c.timeoutIntervalForRequest = 2
        c.timeoutIntervalForResource = 3
        return URLSession(configuration: c)
    }()

    private var base: URL { URL(string: "http://127.0.0.1:\(configuredPort())")! }

    func applicationDidFinishLaunching(_ notification: Notification) {
        statusLine.isEnabled = false
        for i in [openItem, autostartItem, restartItem, loginItem, logsItem, uninstallItem, quitItem] { i.target = self }
        menu.addItem(statusLine)
        menu.addItem(.separator())
        menu.addItem(openItem)
        menu.addItem(.separator())
        menu.addItem(autostartItem)
        menu.addItem(restartItem)
        menu.addItem(loginItem)
        menu.addItem(logsItem)
        menu.addItem(.separator())
        menu.addItem(uninstallItem)
        menu.addItem(quitItem)
        item.menu = menu
        apply(.off, line: "Dienst nicht erreichbar")
        refresh()
        timer = Timer.scheduledTimer(withTimeInterval: 2, repeats: true) { [weak self] _ in self?.refresh() }
        DispatchQueue.main.asyncAfter(deadline: .now() + 1) { [weak self] in self?.firstStart() }
    }

    // MARK: - background service

    private func alert(_ title: String, _ text: String, buttons: [String] = ["OK"]) -> Bool {
        NSApp.activate(ignoringOtherApps: true)
        let a = NSAlert()
        a.messageText = title
        a.informativeText = text
        for b in buttons { a.addButton(withTitle: b) }
        return a.runModal() == .alertFirstButtonReturn
    }

    private let applicationsHint = "Bitte zuerst in den Programme-Ordner ziehen und von dort neu starten. Nur dort findet der Hintergrunddienst seine Dateien."

    /// First start (SPEC 10): hint if not in /Applications, otherwise offer the service setup.
    private func firstStart() {
        if Daemon.installed || UserDefaults.standard.bool(forKey: "setupDeclined") { return }
        if !Daemon.inApplications {
            _ = alert("ADSBWatch liegt nicht im Programme-Ordner", applicationsHint)
            return
        }
        if alert("Hintergrunddienst einrichten?",
                 "Der Dienst fragt den Raspberry Pi ab, verschickt Alarme und speichert Überflüge. Er startet nach jedem Neustart von selbst, auch ohne Anmeldung. Dafür wird das Administrator-Passwort benötigt.",
                 buttons: ["Einrichten", "Später"]) {
            setUpService()
        } else {
            UserDefaults.standard.set(true, forKey: "setupDeclined")
        }
    }

    private func setUpService() {
        if !Daemon.inApplications {
            _ = alert("ADSBWatch liegt nicht im Programme-Ordner", applicationsHint)
            return
        }
        if reachable {
            _ = alert("Es läuft bereits ein Dienst",
                      "Unter Port \(configuredPort()) antwortet schon ein ADSBWatch-Dienst (z. B. von Hand im Terminal gestartet). Bitte zuerst beenden, dann erneut einrichten.")
            return
        }
        busy = true
        Daemon.enable { [weak self] out in
            guard let self = self else { return }
            self.busy = false
            switch out {
            case .cancelled:
                return
            case .failed(let msg):
                _ = self.alert("Einrichten fehlgeschlagen", msg.isEmpty ? "Unbekannter Fehler." : msg)
            case .ok:
                UserDefaults.standard.removeObject(forKey: "setupDeclined")
                self.waitForService(tries: 15) { up in
                    if up {
                        // Settings page first: house position, mail, database path.
                        NSWorkspace.shared.open(self.base.appendingPathComponent("settings.html"))
                    } else {
                        _ = self.alert("Dienst antwortet nicht",
                                       "Der Dienst ist eingerichtet, antwortet aber nicht. Mehr dazu steht in den Logs (Menü: Logs im Finder zeigen).")
                    }
                }
            }
            self.refresh()
        }
    }

    private func waitForService(tries: Int, done: @escaping (Bool) -> Void) {
        var req = URLRequest(url: base.appendingPathComponent("api/health"))
        req.timeoutInterval = 1
        session.dataTask(with: req) { [weak self] _, resp, _ in
            let up = (resp as? HTTPURLResponse)?.statusCode == 200
            DispatchQueue.main.async {
                guard let self = self else { return }
                if up { done(true) } else if tries <= 1 { done(false) } else {
                    DispatchQueue.main.asyncAfter(deadline: .now() + 1) { self.waitForService(tries: tries - 1, done: done) }
                }
            }
        }.resume()
    }

    /// Update (SPEC 10): a new app dragged over the old one has a different version than the
    /// running service; restart the service once (the administrator password is needed only then).
    private func checkVersion(_ s: ServiceStatus) {
        if versionChecked { return }
        versionChecked = true
        let appVersion = Bundle.main.infoDictionary?["CFBundleShortVersionString"] as? String
        guard Daemon.installed, Daemon.inApplications, let av = appVersion, let sv = s.version, av != sv else { return }
        DispatchQueue.main.async { [weak self] in
            guard let self = self, !self.busy else { return }
            if self.alert("Neue Version erkannt",
                          "Die App hat Version \(av), der laufende Dienst noch \(sv). Der Dienst muss neu gestartet werden (Administrator-Passwort).",
                          buttons: ["Dienst neu starten", "Später"]) {
                self.busy = true
                Daemon.restart { [weak self] out in
                    guard let self = self else { return }
                    self.busy = false
                    if case .failed(let msg) = out { _ = self.alert("Neustart fehlgeschlagen", msg) }
                    self.refresh()
                }
            }
        }
    }

    @objc private func toggleLogin() {
        do {
            if LoginItem.enabled {
                try LoginItem.disable()
            } else if !Daemon.inApplications {
                _ = alert("ADSBWatch liegt nicht im Programme-Ordner", applicationsHint)
            } else {
                try LoginItem.enable()
            }
        } catch {
            _ = alert("Änderung fehlgeschlagen", error.localizedDescription)
        }
        loginItem.state = LoginItem.enabled ? .on : .off
    }

    /// Uninstall (SPEC 10): stop and remove the service and the login item, move the app to the
    /// Trash. Settings, database and logs stay.
    @objc private func uninstall() {
        if busy { return }
        if !alert("ADSBWatch deinstallieren?",
                  "Der Hintergrunddienst und der Anmelde-Start werden entfernt und die App kommt in den Papierkorb. Einstellungen, Datenbank (Überflüge) und Logs bleiben erhalten:\n~/Library/Application Support/ADSBWatch\nund ihr gewählter Datenbankpfad.",
                  buttons: ["Deinstallieren", "Abbrechen"]) { return }
        let finish = { [weak self] in
            guard let self = self else { return }
            try? LoginItem.disable()
            var note = "ADSBWatch wurde deinstalliert. Einstellungen und Datenbank bleiben erhalten."
            do {
                try FileManager.default.trashItem(at: URL(fileURLWithPath: Bundle.main.bundlePath), resultingItemURL: nil)
            } catch {
                note = "Dienst und Anmelde-Start sind entfernt. Die App konnte nicht in den Papierkorb gelegt werden; bitte von Hand löschen."
            }
            _ = self.alert("Deinstalliert", note)
            NSApp.terminate(nil)
        }
        if !Daemon.installed {
            finish()
            return
        }
        busy = true
        Daemon.disable { [weak self] out in
            guard let self = self else { return }
            self.busy = false
            switch out {
            case .ok: finish()
            case .cancelled: self.refresh()
            case .failed(let msg):
                _ = self.alert("Deinstallieren fehlgeschlagen", msg)
                self.refresh()
            }
        }
    }

    @objc private func toggleAutostart() {
        if busy { return }
        if !Daemon.installed {
            setUpService()
            return
        }
        if !alert("Autostart ausschalten?",
                  "Der Dienst wird beendet und startet nach einem Neustart nicht mehr von selbst. Einstellungen und Datenbank bleiben erhalten.",
                  buttons: ["Ausschalten", "Abbrechen"]) { return }
        busy = true
        Daemon.disable { [weak self] out in
            guard let self = self else { return }
            self.busy = false
            if case .failed(let msg) = out { _ = self.alert("Ausschalten fehlgeschlagen", msg) }
            self.refresh()
        }
    }

    @objc private func restartService() {
        if busy { return }
        if !Daemon.installed {
            if alert("Dienst nicht eingerichtet", "Der Hintergrunddienst ist noch nicht eingerichtet. Jetzt einrichten?", buttons: ["Einrichten", "Abbrechen"]) {
                setUpService()
            }
            return
        }
        busy = true
        Daemon.restart { [weak self] out in
            guard let self = self else { return }
            self.busy = false
            if case .failed(let msg) = out { _ = self.alert("Neustart fehlgeschlagen", msg) }
            self.refresh()
        }
    }

    @objc private func showLogs() {
        let dir = Daemon.logDir
        try? FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
        let log = dir.appendingPathComponent("adsbwatchd.log")
        if FileManager.default.fileExists(atPath: log.path) {
            NSWorkspace.shared.activateFileViewerSelecting([log])
        } else {
            NSWorkspace.shared.open(dir)
        }
    }

    private func apply(_ h: Health, line: String) {
        let color: NSColor
        switch h {
        case .running: color = NSColor(calibratedRed: 0.13, green: 0.65, blue: 0.25, alpha: 1)
        case .warning: color = NSColor(calibratedRed: 0.95, green: 0.70, blue: 0.0, alpha: 1)
        case .off: color = NSColor.gray
        }
        item.button?.image = planeImage(color: color)
        item.button?.toolTip = "ADSBWatch: " + line
        statusLine.title = line
        openItem.isEnabled = reachable
        autostartItem.state = Daemon.installed ? .on : .off
        autostartItem.isEnabled = !busy
        restartItem.isEnabled = !busy
        loginItem.state = LoginItem.enabled ? .on : .off
        uninstallItem.isEnabled = !busy
    }

    private func refresh() {
        if inFlight { return }
        inFlight = true
        let task = session.dataTask(with: base.appendingPathComponent("api/status")) { [weak self] data, resp, _ in
            var status: ServiceStatus?
            if let data = data, (resp as? HTTPURLResponse)?.statusCode == 200 {
                status = try? JSONDecoder().decode(ServiceStatus.self, from: data)
            }
            DispatchQueue.main.async {
                guard let self = self else { return }
                self.inFlight = false
                self.show(status)
            }
        }
        task.resume()
    }

    private func show(_ s: ServiceStatus?) {
        guard let s = s else {
            reachable = false
            apply(.off, line: "Dienst nicht erreichbar")
            return
        }
        reachable = true
        checkVersion(s)
        let dbBad = (s.db?.ok == false)
        var parts = [s.online ? "Empfänger online" : "Empfänger offline"]
        parts.append("\(s.aircraft) Flugzeuge")
        parts.append("\(s.in_zone ?? 0) in Zone")
        if dbBad { parts.append("Datenbank nicht erreichbar") }
        apply((s.online && !dbBad) ? .running : .warning, line: parts.joined(separator: " · "))
    }

    @objc private func openWeb() {
        NSWorkspace.shared.open(base)
    }

    @objc private func quit() {
        NSApp.terminate(nil)
    }
}

let app = NSApplication.shared
app.setActivationPolicy(.accessory) // no Dock icon (LSUIElement in the bundle later)
let delegate = AppDelegate()
app.delegate = delegate
app.run()
