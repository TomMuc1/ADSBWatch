// Background service (LaunchDaemon) setup for ADSBWatch (SPEC 10).
// The daemon runs as the installing user, not as root; only installing, removing
// and restarting it needs the administrator password (asked by macOS itself).
import AppKit

enum Daemon {
    static let label = "io.github.tommuc1.adsbwatch"
    static let plistPath = "/Library/LaunchDaemons/\(label).plist"

    /// Path of the Go service inside this app bundle.
    static var servicePath: String { Bundle.main.bundlePath + "/Contents/Resources/adsbwatchd" }
    static var inApplications: Bool { Bundle.main.bundlePath.hasPrefix("/Applications/") }
    /// The daemon counts as "autostart on" while its plist is installed.
    static var installed: Bool { FileManager.default.fileExists(atPath: plistPath) }

    static var logDir: URL {
        FileManager.default.homeDirectoryForCurrentUser.appendingPathComponent("Library/Logs/ADSBWatch")
    }

    enum Outcome {
        case ok
        case cancelled
        case failed(String)
    }

    // MARK: - plist

    private static func xml(_ s: String) -> String {
        return s.replacingOccurrences(of: "&", with: "&amp;")
            .replacingOccurrences(of: "<", with: "&lt;")
            .replacingOccurrences(of: ">", with: "&gt;")
    }

    static func plistXML() -> String {
        let home = FileManager.default.homeDirectoryForCurrentUser.path
        let log = logDir.appendingPathComponent("launchd.log").path
        return """
        <?xml version="1.0" encoding="UTF-8"?>
        <!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
        <plist version="1.0">
        <dict>
        \t<key>Label</key>
        \t<string>\(label)</string>
        \t<key>ProgramArguments</key>
        \t<array>
        \t\t<string>\(xml(servicePath))</string>
        \t\t<string>serve</string>
        \t</array>
        \t<key>UserName</key>
        \t<string>\(xml(NSUserName()))</string>
        \t<key>EnvironmentVariables</key>
        \t<dict>
        \t\t<key>HOME</key>
        \t\t<string>\(xml(home))</string>
        \t</dict>
        \t<key>RunAtLoad</key>
        \t<true/>
        \t<key>KeepAlive</key>
        \t<true/>
        \t<key>ThrottleInterval</key>
        \t<integer>10</integer>
        \t<key>StandardOutPath</key>
        \t<string>\(xml(log))</string>
        \t<key>StandardErrorPath</key>
        \t<string>\(xml(log))</string>
        </dict>
        </plist>

        """
    }

    // MARK: - administrator commands

    /// Single-quotes a string for /bin/sh.
    static func shq(_ s: String) -> String {
        return "'" + s.replacingOccurrences(of: "'", with: "'\\''") + "'"
    }

    /// Runs a shell command as administrator via osascript; macOS shows the password dialog.
    private static func runAdmin(_ shell: String, prompt: String, completion: @escaping (Outcome) -> Void) {
        var script = shell.replacingOccurrences(of: "\\", with: "\\\\").replacingOccurrences(of: "\"", with: "\\\"")
        let p = prompt.replacingOccurrences(of: "\\", with: "\\\\").replacingOccurrences(of: "\"", with: "\\\"")
        script = "do shell script \"\(script)\" with prompt \"\(p)\" with administrator privileges"
        DispatchQueue.global().async {
            let proc = Process()
            proc.executableURL = URL(fileURLWithPath: "/usr/bin/osascript")
            proc.arguments = ["-e", script]
            let err = Pipe()
            proc.standardError = err
            proc.standardOutput = Pipe()
            var out: Outcome
            do {
                try proc.run()
                proc.waitUntilExit()
                let msg = String(data: err.fileHandleForReading.readDataToEndOfFile(), encoding: .utf8) ?? ""
                if proc.terminationStatus == 0 {
                    out = .ok
                } else if msg.contains("-128") {
                    out = .cancelled
                } else {
                    out = .failed(msg.trimmingCharacters(in: .whitespacesAndNewlines))
                }
            } catch {
                out = .failed(error.localizedDescription)
            }
            DispatchQueue.main.async { completion(out) }
        }
    }

    /// Creates the log folder and launchd.log as the normal user, so the daemon can write them.
    private static func prepareLogs() {
        let fm = FileManager.default
        try? fm.createDirectory(at: logDir, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
        let f = logDir.appendingPathComponent("launchd.log").path
        if !fm.fileExists(atPath: f) {
            fm.createFile(atPath: f, contents: nil, attributes: [.posixPermissions: 0o600])
        }
    }

    /// Installs the LaunchDaemon plist and loads it (autostart on).
    static func enable(completion: @escaping (Outcome) -> Void) {
        prepareLogs()
        let tmp = NSTemporaryDirectory() + "adsbwatch-\(UUID().uuidString).plist"
        do {
            try plistXML().write(toFile: tmp, atomically: true, encoding: .utf8)
        } catch {
            completion(.failed(error.localizedDescription))
            return
        }
        let dst = shq(plistPath)
        let cmd = "launchctl unload \(dst) 2>/dev/null; cp \(shq(tmp)) \(dst) && chown root:wheel \(dst) && chmod 644 \(dst) && launchctl load -w \(dst)"
        runAdmin(cmd, prompt: "ADSBWatch richtet den Hintergrunddienst ein.") { out in
            try? FileManager.default.removeItem(atPath: tmp)
            completion(out)
        }
    }

    /// Stops the service and removes the plist (autostart off).
    static func disable(completion: @escaping (Outcome) -> Void) {
        let dst = shq(plistPath)
        runAdmin("launchctl unload -w \(dst); rm -f \(dst)", prompt: "ADSBWatch schaltet den Autostart des Dienstes aus.", completion: completion)
    }

    static func restart(completion: @escaping (Outcome) -> Void) {
        runAdmin("launchctl kickstart -k system/\(label)", prompt: "ADSBWatch startet den Dienst neu.", completion: completion)
    }
}

/// Starts the menu bar icon at login via a per-user LaunchAgent (no administrator password).
enum LoginItem {
    static let label = "io.github.tommuc1.adsbwatch.menubar"
    static var plistURL: URL {
        FileManager.default.homeDirectoryForCurrentUser
            .appendingPathComponent("Library/LaunchAgents/\(label).plist")
    }
    static var enabled: Bool { FileManager.default.fileExists(atPath: plistURL.path) }

    private static func xml(_ s: String) -> String {
        return s.replacingOccurrences(of: "&", with: "&amp;")
            .replacingOccurrences(of: "<", with: "&lt;")
            .replacingOccurrences(of: ">", with: "&gt;")
    }

    /// Takes effect at the next login; no KeepAlive, so "Beenden" really quits the icon.
    static func enable() throws {
        let exe = Bundle.main.bundlePath + "/Contents/MacOS/ADSBWatch"
        let xmlText = """
        <?xml version="1.0" encoding="UTF-8"?>
        <!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
        <plist version="1.0">
        <dict>
        \t<key>Label</key>
        \t<string>\(label)</string>
        \t<key>ProgramArguments</key>
        \t<array>
        \t\t<string>\(xml(exe))</string>
        \t</array>
        \t<key>RunAtLoad</key>
        \t<true/>
        \t<key>ProcessType</key>
        \t<string>Interactive</string>
        </dict>
        </plist>

        """
        let dir = plistURL.deletingLastPathComponent()
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        try xmlText.write(to: plistURL, atomically: true, encoding: .utf8)
    }

    static func disable() throws {
        if enabled { try FileManager.default.removeItem(at: plistURL) }
    }
}
