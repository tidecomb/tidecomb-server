// The optional server environment file behind "Advanced Settings...".
//
// `Tidecomb Server.app` builds the environment of its `tidecomb serve` child
// itself, so a user has no other way to set a TIDECOMB_* variable (metrics
// token, trusted proxies, password policy, ...) — `launchctl setenv` is lost at
// reboot and a LaunchAgent is not something to ask a normal user to write. This
// file is that way: one KEY=VALUE per line, in the same folder as index.db
// (~/Library/Application Support/tidecomb/server.env), using the same variable
// names the container docs use. Design record: TC-0185.
//
// Foundation only, no AppKit, so it can be unit-tested with plain `swiftc`
// (`task macos:test`). The rules are deliberately about SYNTAX and about what
// the file may touch; they do not re-implement the server's value checks (a
// malformed CIDR list stops the server at startup, and the app rolls the file
// back when that happens — see AppDelegate.applyEnvFile).
//
// Format:
//
//   # comment (a whole line only: '#' inside a value is part of the value)
//   TIDECOMB_METRICS_TOKEN=abc123
//   TIDECOMB_PASSWORD_POLICY = "standard"      # NOT valid: no trailing comments
//
// Spaces around '=' and around the value are ignored; one pair of matching
// single or double quotes around the whole value is removed. There is no
// escaping, no expansion and no multi-line value.

import Foundation

enum EnvFile {
    struct Entry: Equatable {
        let name: String
        let value: String
        let line: Int
    }

    struct Issue: Equatable {
        enum Severity { case error, warning }
        let line: Int
        let severity: Severity
        let message: String
    }

    struct Parsed {
        /// Only lines that are valid; a line with an error contributes nothing.
        var entries: [Entry] = []
        var issues: [Issue] = []

        var errors: [Issue] { issues.filter { $0.severity == .error } }
        var warnings: [Issue] { issues.filter { $0.severity == .warning } }
        var hasErrors: Bool { !errors.isEmpty }
    }

    /// The file may only set variables the server reads. This prefix is what
    /// keeps it from overriding PATH, which the wrapper prepends with the
    /// bundled Helpers so the server finds the vendored ffmpeg and friends.
    static let prefix = "TIDECOMB_"

    /// Set by the wrapper itself (first-run seed), never from this file: the seed
    /// is for one launch and its password must not sit in a text file.
    static let reserved: Set<String> = [
        "TIDECOMB_ADMIN_USER",
        "TIDECOMB_ADMIN_PASSWORD",
    ]

    /// Variables the server reads today (grep `envStr|envInt|envBool` in
    /// internal/cli). An unknown name is only a WARNING: a newer server may read
    /// one this list does not know yet, and a typo is worth a hint, not a block.
    static let known: Set<String> = [
        "TIDECOMB_CONVERT_WORKERS",
        "TIDECOMB_DATA_DIR",
        "TIDECOMB_DB_PATH",
        "TIDECOMB_LOG_FILE",
        "TIDECOMB_LOG_LEVEL",
        "TIDECOMB_MAINTENANCE_HOUR",
        "TIDECOMB_METRICS_TOKEN",
        "TIDECOMB_NICE",
        "TIDECOMB_PASSWORD_POLICY",
        "TIDECOMB_SECURE_COOKIES",
        "TIDECOMB_TOKEN",
        "TIDECOMB_TRANSCODE_FALLBACK",
        "TIDECOMB_TRANSCODE_MAX_HEIGHT",
        "TIDECOMB_TRANSCODE_SESSIONS",
        "TIDECOMB_TRUSTED_PROXIES",
        "TIDECOMB_WHISPER_MODEL",
    ]

    /// What a new file starts with: help, not settings.
    static let template = """
        # Tidecomb server settings. One NAME=VALUE per line; '#' starts a comment line.
        # Names must start with TIDECOMB_. Saving restarts the server; if it will not
        # start with the new settings, the previous ones are restored.
        #
        # Prometheus scrape token (turns /metrics on; see docs/user/metrics.md):
        # TIDECOMB_METRICS_TOKEN=
        #
        # Behind a reverse proxy or tunnel (docs/user/deploy-container.md):
        # TIDECOMB_TRUSTED_PROXIES=127.0.0.1
        #
        # Weakest password policy allowed: home, standard or exposed:
        # TIDECOMB_PASSWORD_POLICY=standard

        """

    // MARK: - Parsing

    static func parse(_ text: String) -> Parsed {
        var result = Parsed()
        var firstLineOf: [String: Int] = [:]

        for (offset, raw) in text.components(separatedBy: .newlines).enumerated() {
            let number = offset + 1
            let line = raw.trimmingCharacters(in: .whitespaces)
            if line.isEmpty || line.hasPrefix("#") { continue }

            func fail(_ message: String) {
                result.issues.append(Issue(line: number, severity: .error, message: message))
            }

            guard let eq = line.firstIndex(of: "=") else {
                fail("expected NAME=value")
                continue
            }
            let name = String(line[..<eq]).trimmingCharacters(in: .whitespaces)
            let value = unquote(String(line[line.index(after: eq)...])
                .trimmingCharacters(in: .whitespaces))

            if !isValidName(name) {
                fail("\"\(name)\" is not a valid name (capital letters, digits and underscores)")
                continue
            }
            if !name.hasPrefix(prefix) {
                fail("\(name): only \(prefix)… variables can be set here")
                continue
            }
            if reserved.contains(name) {
                fail("\(name) is only used to create the first account and cannot be set here")
                continue
            }
            if let first = firstLineOf[name] {
                fail("\(name) is already set on line \(first)")
                continue
            }
            firstLineOf[name] = number

            if !known.contains(name) {
                result.issues.append(Issue(
                    line: number, severity: .warning,
                    message: "\(name) is not a setting this version of the server reads"))
            }
            result.entries.append(Entry(name: name, value: value, line: number))
        }
        return result
    }

    private static func isValidName(_ name: String) -> Bool {
        guard let first = name.unicodeScalars.first,
              first.value >= 65 && first.value <= 90 else { return false } // A-Z
        return name.unicodeScalars.allSatisfy {
            ($0.value >= 65 && $0.value <= 90)       // A-Z
                || ($0.value >= 48 && $0.value <= 57) // 0-9
                || $0 == "_"
        }
    }

    private static func unquote(_ value: String) -> String {
        guard value.count >= 2, let first = value.first, first == value.last,
              first == "\"" || first == "'" else { return value }
        return String(value.dropFirst().dropLast())
    }

    // MARK: - Merging

    /// The child's environment: the inherited one with the file's valid entries
    /// laid over it. The caller applies PATH and the first-run seed AFTER this, so
    /// neither can be overridden from the file (the parser already refuses both).
    static func environment(merging parsed: Parsed,
                            into base: [String: String]) -> [String: String] {
        var env = base
        for entry in parsed.entries { env[entry.name] = entry.value }
        return env
    }

    // MARK: - Storage

    /// Beside index.db: Go's os.UserConfigDir() is ~/Library/Application Support
    /// on macOS and the server appends "tidecomb".
    static var fileURL: URL {
        let support = FileManager.default.urls(for: .applicationSupportDirectory,
                                               in: .userDomainMask)[0]
        return support.appendingPathComponent("tidecomb/server.env")
    }

    /// nil when there is no file (the normal case).
    static func readText(at url: URL = fileURL) -> String? {
        try? String(contentsOf: url, encoding: .utf8)
    }

    /// Mode 600: it can hold a scrape token or the API token. Written
    /// to a temp file in the same folder and moved over, so a crash mid-save
    /// cannot leave a half-written file for the next launch to parse.
    static func write(_ text: String, to url: URL = fileURL) throws {
        let fm = FileManager.default
        try fm.createDirectory(at: url.deletingLastPathComponent(),
                               withIntermediateDirectories: true)
        let tmp = url.deletingLastPathComponent()
            .appendingPathComponent(".server.env.\(ProcessInfo.processInfo.processIdentifier).tmp")
        try text.write(to: tmp, atomically: false, encoding: .utf8)
        try fm.setAttributes([.posixPermissions: 0o600], ofItemAtPath: tmp.path)
        if fm.fileExists(atPath: url.path) {
            _ = try fm.replaceItemAt(url, withItemAt: tmp)
        } else {
            try fm.moveItem(at: tmp, to: url)
        }
    }

    /// Put the file back the way it was: `previous == nil` means there was none.
    static func restore(_ previous: String?, at url: URL = fileURL) throws {
        if let previous {
            try write(previous, to: url)
        } else if FileManager.default.fileExists(atPath: url.path) {
            try FileManager.default.removeItem(at: url)
        }
    }
}
