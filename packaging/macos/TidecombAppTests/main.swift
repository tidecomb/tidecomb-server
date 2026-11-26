// Tests for EnvFile.swift. No XCTest: the app is built with bare `swiftc`, so
// these are too. Run with `task macos:test`, which compiles this file together
// with TidecombApp/EnvFile.swift (only the file named main.swift may hold
// top-level code, hence this directory and name).

import Foundation

var failures = 0
var checks = 0

func expect(_ condition: @autoclosure () -> Bool, _ what: String,
            file: StaticString = #file, line: UInt = #line) {
    checks += 1
    if !condition() {
        failures += 1
        print("FAIL line \(line): \(what)")
    }
}

func errors(_ text: String) -> [String] { EnvFile.parse(text).errors.map(\.message) }

// --- the happy path -------------------------------------------------------

do {
    let p = EnvFile.parse("""
        # a comment
        TIDECOMB_METRICS_TOKEN=abc123

        TIDECOMB_PASSWORD_POLICY = standard
        """)
    expect(!p.hasErrors, "valid file has no errors")
    expect(p.entries.map(\.name) == ["TIDECOMB_METRICS_TOKEN", "TIDECOMB_PASSWORD_POLICY"],
           "entries in file order")
    expect(p.entries[1].value == "standard", "spaces around = and value are ignored")
    expect(p.entries[1].line == 4, "line numbers count blanks and comments")
    expect(p.issues.isEmpty, "known names give no warning")
}

do {
    expect(EnvFile.parse("").entries.isEmpty, "empty file")
    expect(!EnvFile.parse("").hasErrors, "empty file is valid")
    expect(!EnvFile.parse(EnvFile.template).hasErrors, "the template is valid")
    expect(EnvFile.parse(EnvFile.template).entries.isEmpty, "the template sets nothing")
    expect(EnvFile.parse("\r\nTIDECOMB_NICE=5\r\n").entries.count == 1, "CRLF line endings")
}

// --- values ---------------------------------------------------------------

do {
    func value(_ s: String) -> String? { EnvFile.parse("TIDECOMB_TOKEN=\(s)").entries.first?.value }
    expect(value("\"quoted value\"") == "quoted value", "double quotes removed")
    expect(value("'single'") == "single", "single quotes removed")
    expect(value("\"mismatched'") == "\"mismatched'", "mismatched quotes kept")
    expect(value("\"") == "\"", "a lone quote is kept")
    expect(value("") == "", "empty value allowed")
    expect(value("a=b=c") == "a=b=c", "only the first = splits")
    expect(value("tok#en") == "tok#en", "# inside a value is part of it")
    expect(value("  spaced  ") == "spaced", "outer spaces trimmed")
    expect(value("\"  keep inner  \"") == "  keep inner  ", "inner spaces kept inside quotes")
}

// --- errors ---------------------------------------------------------------

do {
    expect(errors("not a setting").count == 1, "line without = is an error")
    expect(errors("=value").count == 1, "missing name")
    expect(errors("tidecomb_nice=5").count == 1, "lower case name")
    expect(errors("TIDECOMB NICE=5").count == 1, "space in name")
    expect(errors("1TIDECOMB_X=5").count == 1, "name starting with a digit")
    expect(errors("export TIDECOMB_NICE=5").count == 1, "shell 'export' is not accepted")

    // The prefix rule is what protects PATH and the bundled helpers.
    expect(errors("PATH=/tmp").count == 1, "PATH cannot be set")
    expect(errors("DYLD_INSERT_LIBRARIES=/x").count == 1, "non-TIDECOMB names rejected")
    expect(errors("HOME=/x").count == 1, "HOME cannot be set")

    // The first-run seed must not live in a file.
    expect(errors("TIDECOMB_ADMIN_PASSWORD=hunter2").count == 1, "admin password reserved")
    expect(errors("TIDECOMB_ADMIN_USER=root").count == 1, "admin user reserved")

    let dup = EnvFile.parse("TIDECOMB_NICE=5\nTIDECOMB_NICE=10")
    expect(dup.errors.count == 1 && dup.errors[0].line == 2, "duplicate flagged on its line")
    expect(dup.entries.count == 1 && dup.entries[0].value == "5", "first duplicate wins, second dropped")
    expect(dup.errors[0].message.contains("line 1"), "duplicate message points at the first")
}

// --- warnings are not errors ---------------------------------------------

do {
    let p = EnvFile.parse("TIDECOMB_FUTURE_SETTING=1")
    expect(!p.hasErrors, "unknown TIDECOMB_ name is not an error")
    expect(p.warnings.count == 1, "unknown name is a warning")
    expect(p.entries.count == 1, "unknown name is still applied")
}

// --- one bad line does not take the others with it ------------------------

do {
    let p = EnvFile.parse("TIDECOMB_NICE=5\nbogus\nTIDECOMB_LOG_LEVEL=debug")
    expect(p.errors.count == 1 && p.errors[0].line == 2, "error on the bad line only")
    expect(p.entries.map(\.name) == ["TIDECOMB_NICE", "TIDECOMB_LOG_LEVEL"], "valid lines kept")
}

// --- merging --------------------------------------------------------------

do {
    let base = ["PATH": "/usr/bin", "TIDECOMB_NICE": "1", "HOME": "/Users/x"]
    let p = EnvFile.parse("TIDECOMB_NICE=9\nTIDECOMB_LOG_LEVEL=debug\nPATH=/evil")
    let env = EnvFile.environment(merging: p, into: base)
    expect(env["TIDECOMB_NICE"] == "9", "file overrides an inherited TIDECOMB_ value")
    expect(env["TIDECOMB_LOG_LEVEL"] == "debug", "file adds a value")
    expect(env["PATH"] == "/usr/bin", "PATH from the file is refused, base kept")
    expect(env["HOME"] == "/Users/x", "unrelated values untouched")
}

// --- storage --------------------------------------------------------------

do {
    let dir = FileManager.default.temporaryDirectory
        .appendingPathComponent("envfile-test-\(ProcessInfo.processInfo.processIdentifier)")
    defer { try? FileManager.default.removeItem(at: dir) }
    let url = dir.appendingPathComponent("tidecomb/server.env")

    expect(EnvFile.readText(at: url) == nil, "no file reads as nil")

    do {
        try EnvFile.write("TIDECOMB_NICE=5\n", to: url)
        expect(EnvFile.readText(at: url) == "TIDECOMB_NICE=5\n", "round trip")
        let mode = (try FileManager.default.attributesOfItem(atPath: url.path)[.posixPermissions]
            as? NSNumber)?.intValue
        expect(mode == 0o600, "file is mode 600, got \(String(describing: mode))")

        try EnvFile.write("TIDECOMB_NICE=9\n", to: url)
        expect(EnvFile.readText(at: url) == "TIDECOMB_NICE=9\n", "overwrite")
        let mode2 = (try FileManager.default.attributesOfItem(atPath: url.path)[.posixPermissions]
            as? NSNumber)?.intValue
        expect(mode2 == 0o600, "overwrite keeps mode 600, got \(String(describing: mode2))")
        let leftovers = try FileManager.default.contentsOfDirectory(atPath: url.deletingLastPathComponent().path)
        expect(leftovers == ["server.env"], "no temp file left behind: \(leftovers)")

        // Rollback: restoring a previous text, then restoring "no file".
        try EnvFile.restore("TIDECOMB_NICE=5\n", at: url)
        expect(EnvFile.readText(at: url) == "TIDECOMB_NICE=5\n", "restore previous text")
        try EnvFile.restore(nil, at: url)
        expect(EnvFile.readText(at: url) == nil, "restore nil removes the file")
        try EnvFile.restore(nil, at: url)
        expect(true, "restore nil with no file is a no-op")
    } catch {
        expect(false, "storage threw: \(error)")
    }
}

print("\(checks - failures)/\(checks) checks passed")
exit(failures == 0 ? 0 : 1)
