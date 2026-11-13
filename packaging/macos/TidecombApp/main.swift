// Menu-bar (LSUIElement) wrapper for the Tidecomb server.
//
// It supervises the bundled `tidecomb serve` child process and offers "Open
// Dashboard" / "Share on local network" / "Quit" from a status-bar item. The
// bundled media tools (ffmpeg, exiftool, kid3-cli, libheif) live in
// Contents/Helpers and are found by the server via $PATH, so no server-side
// code changes are needed.
//
// Two responsibilities beyond supervising the process:
//
//   1. First-run admin account. `tidecomb serve` refuses to bind a non-loopback
//      address with no credentials (internal/cli/serve.go), so sharing over the
//      LAN requires an account. There is no `tidecomb user` CLI — the supported path
//      is the one-time $TIDECOMB_ADMIN_USER/$TIDECOMB_ADMIN_PASSWORD seed, which only
//      applies while the users table is empty.
//
//   2. Bonjour advertisement. We register through Apple's dns_sd rather than
//      the server's own Go responder: mDNSResponder owns port 5353, handles
//      probing/conflict resolution and name uniquing, and re-advertises across
//      network changes for free. The child is therefore always launched with
//      --announce=false — two responders publishing the same instance produce
//      duplicate browse results — and with --announced-externally, so
//      Settings > Server reports this app as the advertiser instead of
//      telling a user to set a flag that would start a conflicting second
//      responder.
//
// Compiled on macOS in Phase 2 (`swiftc`, no Apple account required). See
// TC-0003.

import AppKit
import Foundation
import dnssd

// MARK: - Discovery contract (mirrors internal/discovery)

private enum Discovery {
    static let serviceType = "_tidecomb._tcp"
    static let domain = "local."
    static let apiVersion = "0.1.0" // keep in step with server.APIVersion

    static var txtRecord: [String: String] {
        ["api": apiVersion, "path": "/api", "proto": "http"]
    }
}

private enum PrefKey {
    static let didSeedAdmin = "DidSeedAdmin"
    static let shareOnLocalNetwork = "ShareOnLocalNetwork"
}

private let serverPort: UInt16 = 8080

// MARK: - Bonjour

/// Publishes the running server over mDNS via the system Bonjour responder.
///
/// `DNSServiceRegister` is the low-level C API and the right one here:
/// `NetService`'s publish path is deprecated in current SDKs, and Network
/// framework's `NWListener` wants to own the listening socket — which belongs
/// to the Go child process, not to us.
final class BonjourAdvertiser {
    private var serviceRef: DNSServiceRef?

    var isAdvertising: Bool { serviceRef != nil }

    func start(name: String, port: UInt16, txt: [String: String]) {
        stop()

        var record = TXTRecordRef()
        TXTRecordCreate(&record, 0, nil)
        defer { TXTRecordDeallocate(&record) }

        for (key, value) in txt {
            let bytes = Array(value.utf8)
            let status = bytes.withUnsafeBytes { buffer in
                TXTRecordSetValue(&record, key, UInt8(bytes.count), buffer.baseAddress)
            }
            if status != kDNSServiceErr_NoError {
                NSLog("Tidecomb: TXT key \(key) rejected (\(status))")
            }
        }

        var ref: DNSServiceRef?
        let status = DNSServiceRegister(
            &ref,
            0,                              // flags: allow automatic renaming on conflict
            0,                              // interfaceIndex 0: all interfaces
            name,
            Discovery.serviceType,
            Discovery.domain,
            nil,                            // host: mDNSResponder uses this machine's name
            port.bigEndian,                 // dns_sd wants network byte order
            TXTRecordGetLength(&record),
            TXTRecordGetBytesPtr(&record),
            nil,                            // no callback; registration is fire-and-forget
            nil
        )
        guard status == kDNSServiceErr_NoError, let ref else {
            // Non-fatal: the server still works, it just has to be found by
            // typing its address.
            NSLog("Tidecomb: Bonjour registration failed (\(status))")
            return
        }

        DNSServiceSetDispatchQueue(ref, DispatchQueue.main)
        serviceRef = ref
    }

    /// Withdraws the advertisement. Deallocating the ref sends the mDNS goodbye
    /// packets, without which clients keep offering a dead server from cache.
    func stop() {
        guard let ref = serviceRef else { return }
        DNSServiceRefDeallocate(ref)
        serviceRef = nil
    }
}

// MARK: - App

final class AppDelegate: NSObject, NSApplicationDelegate {
    private var statusItem: NSStatusItem!
    private var shareMenuItem: NSMenuItem!
    private var server: Process?
    private let advertiser = BonjourAdvertiser()
    private let defaults = UserDefaults.standard

    /// Buffers the child's stderr so a startup failure can be shown to the user
    /// instead of silently terminating a menu-bar app with no window.
    private var serverErrOutput = Data()
    private let serverErrQueue = DispatchQueue(label: "server-stderr")

    private let dashboardURL = URL(string: "http://127.0.0.1:\(serverPort)/")!

    private var sharingEnabled: Bool {
        get { defaults.bool(forKey: PrefKey.shareOnLocalNetwork) }
        set { defaults.set(newValue, forKey: PrefKey.shareOnLocalNetwork) }
    }

    func applicationDidFinishLaunching(_ notification: Notification) {
        // Sharing is on by default: this app exists to serve the native mobile
        // clients, and a server only reachable from its own machine would not.
        defaults.register(defaults: [PrefKey.shareOnLocalNetwork: true])

        setupStatusItem()

        var seed: (user: String, password: String)?
        if !defaults.bool(forKey: PrefKey.didSeedAdmin) {
            guard let credentials = promptForAdminAccount() else {
                NSApp.terminate(nil)
                return
            }
            seed = credentials
        }
        startServer(seed: seed)
    }

    func applicationWillTerminate(_ notification: Notification) {
        advertiser.stop()
        stopServer()
    }

    // MARK: - Menu bar

    private func setupStatusItem() {
        statusItem = NSStatusBar.system.statusItem(withLength: NSStatusItem.variableLength)
        if let button = statusItem.button {
            button.image = NSImage(systemSymbolName: "photo.stack",
                                   accessibilityDescription: "Tidecomb Server")
            button.image?.isTemplate = true
        }
        let menu = NSMenu()
        menu.addItem(withTitle: "Open Dashboard",
                     action: #selector(openDashboard), keyEquivalent: "o")

        shareMenuItem = NSMenuItem(title: "Share on Local Network",
                                   action: #selector(toggleSharing), keyEquivalent: "")
        shareMenuItem.state = sharingEnabled ? .on : .off
        menu.addItem(shareMenuItem)

        menu.addItem(.separator())
        menu.addItem(withTitle: "Quit Tidecomb",
                     action: #selector(quit), keyEquivalent: "q")
        statusItem.menu = menu
    }

    // MARK: - First-run admin account

    /// Collects the initial admin credentials. Returns nil if the user cancels,
    /// in which case there is nothing to run and the app exits.
    ///
    /// The password is passed straight to the child's environment for the single
    /// seeding launch and never written to disk — `EnsureAdmin` only seeds while
    /// the users table is empty, so later launches need no credentials at all.
    private func promptForAdminAccount() -> (user: String, password: String)? {
        NSApp.activate(ignoringOtherApps: true)

        let userField = NSTextField(frame: NSRect(x: 0, y: 30, width: 260, height: 24))
        userField.placeholderString = "Username"
        let passwordField = NSSecureTextField(frame: NSRect(x: 0, y: 0, width: 260, height: 24))
        passwordField.placeholderString = "Password"

        let accessory = NSView(frame: NSRect(x: 0, y: 0, width: 260, height: 58))
        accessory.addSubview(userField)
        accessory.addSubview(passwordField)

        while true {
            let alert = NSAlert()
            alert.messageText = "Welcome to Tidecomb"
            alert.informativeText = """
                Create an administrator account. You will use it to sign in \
                from this Mac and from the mobile apps on your network.
                """
            alert.alertStyle = .informational
            alert.accessoryView = accessory
            alert.addButton(withTitle: "Continue")
            alert.addButton(withTitle: "Quit")
            alert.window.initialFirstResponder = userField

            guard alert.runModal() == .alertFirstButtonReturn else { return nil }

            let user = userField.stringValue.trimmingCharacters(in: .whitespaces)
            let password = passwordField.stringValue
            if !user.isEmpty && !password.isEmpty {
                return (user, password)
            }
            // Empty fields would leave the server with no account and no way to
            // bind the LAN, so ask again rather than starting a doomed server.
        }
    }

    // MARK: - Server lifecycle

    private var contentsDir: URL {
        Bundle.main.bundleURL.appendingPathComponent("Contents")
    }

    private var listenAddress: String {
        sharingEnabled ? "0.0.0.0:\(serverPort)" : "127.0.0.1:\(serverPort)"
    }

    private func startServer(seed: (user: String, password: String)? = nil) {
        let serverExe = contentsDir.appendingPathComponent("MacOS/tidecomb-server")
        let helpers = contentsDir.appendingPathComponent("Helpers")

        let proc = Process()
        proc.executableURL = serverExe
        // --announce=false: this app publishes via Bonjour instead, and two
        // responders on one server collide. --announced-externally tells the
        // server as much, so Settings > Server reports "advertised by the app"
        // rather than telling a macOS user to set --announce — which would
        // start a second, conflicting responder. It describes who is
        // responsible for advertising, not whether "Share on Local Network"
        // currently has it doing so, so it is passed regardless of
        // sharingEnabled.
        proc.arguments = ["serve", "--addr", listenAddress, "--announce=false", "--announced-externally"]

        // Prepend bundled helpers so exec.LookPath("ffmpeg") etc. resolve to
        // the vendored binaries rather than anything on the user's system.
        var env = ProcessInfo.processInfo.environment
        let path = env["PATH"] ?? "/usr/bin:/bin"
        env["PATH"] = helpers.path + ":" + path
        if let seed {
            env["TIDECOMB_ADMIN_USER"] = seed.user
            env["TIDECOMB_ADMIN_PASSWORD"] = seed.password
        }
        proc.environment = env

        serverErrOutput = Data()
        let errPipe = Pipe()
        proc.standardError = errPipe
        errPipe.fileHandleForReading.readabilityHandler = { [weak self] handle in
            let chunk = handle.availableData
            guard !chunk.isEmpty, let self else { return }
            self.serverErrQueue.sync { self.serverErrOutput.append(chunk) }
        }

        proc.terminationHandler = { [weak self] _ in
            // If the server exits on its own, don't leave a dangling menu-bar
            // app — but say why first. The common cause is a refused bind.
            DispatchQueue.main.async {
                guard let self else { return }
                self.presentFatal("""
                    The Tidecomb server stopped unexpectedly.

                    \(self.collectedServerError())
                    """)
            }
        }

        do {
            try proc.run()
            server = proc
            // Only mark the account seeded once the server actually accepted it.
            if seed != nil {
                defaults.set(true, forKey: PrefKey.didSeedAdmin)
            }
            advertiseWhenReady()
        } catch {
            presentFatal("Could not start the Tidecomb server:\n\(error.localizedDescription)")
        }
    }

    private func stopServer() {
        guard let proc = server, proc.isRunning else { return }
        proc.terminationHandler = nil
        (proc.standardError as? Pipe)?.fileHandleForReading.readabilityHandler = nil
        proc.terminate()
        server = nil
    }

    private func collectedServerError() -> String {
        let text = serverErrQueue.sync { String(data: serverErrOutput, encoding: .utf8) ?? "" }
        let trimmed = text.trimmingCharacters(in: .whitespacesAndNewlines)
        return trimmed.isEmpty ? "No error output was produced." : trimmed
    }

    // MARK: - Advertisement

    /// Waits for the server to answer before publishing it.
    ///
    /// Registering eagerly would advertise a service that may never come up —
    /// clients would find it, fail to connect, and blame the network.
    private func advertiseWhenReady() {
        guard sharingEnabled else { return }

        let probe = URL(string: "http://127.0.0.1:\(serverPort)/api/version")!
        DispatchQueue.global(qos: .utility).async { [weak self] in
            for _ in 0..<40 { // ~10s at 250ms
                if let response = try? Data(contentsOf: probe), !response.isEmpty {
                    DispatchQueue.main.async { self?.startAdvertising() }
                    return
                }
                Thread.sleep(forTimeInterval: 0.25)
            }
            NSLog("Tidecomb: server did not answer; skipping Bonjour registration")
        }
    }

    private func startAdvertising() {
        guard sharingEnabled else { return }
        advertiser.start(name: instanceName(), port: serverPort, txt: Discovery.txtRecord)
    }

    /// The name shown in client pickers. `localizedName` is the friendly
    /// "Mike's Mac mini" from Sharing preferences; dns_sd handles uniquing if
    /// two machines somehow share it.
    private func instanceName() -> String {
        let name = Host.current().localizedName?.trimmingCharacters(in: .whitespaces) ?? ""
        return name.isEmpty ? "Tidecomb" : name
    }

    // MARK: - Actions

    @objc private func openDashboard() {
        NSWorkspace.shared.open(dashboardURL)
    }

    /// Toggling rebinds the server, so the child has to be restarted: the listen
    /// address is fixed at process start.
    @objc private func toggleSharing() {
        sharingEnabled.toggle()
        shareMenuItem.state = sharingEnabled ? .on : .off

        advertiser.stop()
        stopServer()
        startServer()
    }

    @objc private func quit() {
        advertiser.stop()
        stopServer()
        NSApp.terminate(nil)
    }

    private func presentFatal(_ message: String) {
        let alert = NSAlert()
        alert.messageText = "Tidecomb Server"
        alert.informativeText = message
        alert.alertStyle = .critical
        alert.runModal()
        NSApp.terminate(nil)
    }
}

let app = NSApplication.shared
let delegate = AppDelegate()
app.delegate = delegate
app.setActivationPolicy(.accessory) // menu-bar only, no Dock icon (matches LSUIElement)
app.run()
