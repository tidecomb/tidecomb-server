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
//   3. Server settings. The child's environment is the app's own plus an
//      optional ~/Library/Application Support/tidecomb/server.env (EnvFile.swift),
//      which "Advanced Settings..." edits (AdvancedSettings.swift). Saving
//      restarts the server and, if it does not come up, puts the previous file
//      back (applyEnvFile). See TC-0185.
//
//   4. Start at Login. A "Start at Login" menu item registers the app itself
//      as a login item (SMAppService.mainApp), offered once on first run and
//      never turned on without asking. This is login, not boot: nothing runs
//      until a user logs in, so a headless machine also needs automatic login.
//      The state is read back from the system each time the menu opens, since
//      the user can also change it in System Settings > General > Login Items.
//
// Compiled on macOS in Phase 2 (`swiftc`, no Apple account required): this file
// plus EnvFile.swift and AdvancedSettings.swift. See TC-0003.

import AppKit
import Foundation
import ServiceManagement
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
    static let didOfferLoginItem = "DidOfferLoginItem"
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

final class AppDelegate: NSObject, NSApplicationDelegate, NSMenuDelegate {
    private var statusItem: NSStatusItem!
    private var shareMenuItem: NSMenuItem!
    private var loginMenuItem: NSMenuItem!
    private var server: Process?
    private let advertiser = BonjourAdvertiser()
    private let defaults = UserDefaults.standard
    private var settingsController: AdvancedSettingsController?

    /// Set while a restart from "Advanced Settings..." is waiting to learn
    /// whether the server came up. Called once, with nil on success or the
    /// server's error text; nil here means a normal start, where an early exit
    /// is fatal.
    private var startupCheck: ((String?) -> Void)?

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

        installEditMenu()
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
        // After the run loop is up, so the offer follows the admin prompt
        // rather than racing it, and only when the server actually started.
        DispatchQueue.main.async { [weak self] in self?.offerLoginItemOnce() }
    }

    func applicationWillTerminate(_ notification: Notification) {
        advertiser.stop()
        stopServer()
    }

    // MARK: - Menu bar

    private func setupStatusItem() {
        statusItem = NSStatusBar.system.statusItem(withLength: NSStatusItem.variableLength)
        if let button = statusItem.button {
            // The Tidecomb "T" (StatusIconTemplate.png and its @2x, bundled by
            // build-dmg.sh): black on transparent, so as a template image the
            // menu bar tints it for light, dark and a highlighted item. The SF
            // Symbol is only the fallback if the resource is ever missing.
            let image = Bundle.main.image(forResource: "StatusIconTemplate")
                ?? NSImage(systemSymbolName: "photo.stack",
                           accessibilityDescription: nil)
            image?.isTemplate = true
            image?.accessibilityDescription = "Tidecomb Server"
            button.image = image
        }
        let menu = NSMenu()
        menu.addItem(withTitle: "Open Dashboard",
                     action: #selector(openDashboard), keyEquivalent: "o")

        shareMenuItem = NSMenuItem(title: "Share on Local Network",
                                   action: #selector(toggleSharing), keyEquivalent: "")
        shareMenuItem.state = sharingEnabled ? .on : .off
        menu.addItem(shareMenuItem)

        loginMenuItem = NSMenuItem(title: "Start at Login",
                                   action: #selector(toggleLoginItem), keyEquivalent: "")
        menu.addItem(loginMenuItem)

        menu.addItem(withTitle: "Advanced Settings…",
                     action: #selector(openAdvancedSettings), keyEquivalent: ",")

        menu.addItem(.separator())
        menu.addItem(withTitle: "Quit Tidecomb",
                     action: #selector(quit), keyEquivalent: "q")
        menu.delegate = self
        statusItem.menu = menu
        refreshLoginMenuItem()
    }

    func menuWillOpen(_ menu: NSMenu) {
        refreshLoginMenuItem()
    }

    // MARK: - Start at Login

    private var loginItemEnabled: Bool {
        SMAppService.mainApp.status == .enabled
    }

    /// Reads the state back from the system rather than from a preference:
    /// System Settings > General > Login Items can change it behind our back.
    private func refreshLoginMenuItem() {
        loginMenuItem.state = loginItemEnabled ? .on : .off
    }

    @objc private func toggleLoginItem() {
        setLoginItem(!loginItemEnabled)
    }

    /// Registers or unregisters the app as a login item. `.requiresApproval`
    /// means the user switched it off in System Settings; only they can turn
    /// it back on there, so open that pane rather than fail silently.
    private func setLoginItem(_ on: Bool) {
        do {
            if on {
                try SMAppService.mainApp.register()
            } else {
                try SMAppService.mainApp.unregister()
            }
        } catch {
            if on && SMAppService.mainApp.status == .requiresApproval {
                showAlert("Allow Tidecomb Server in Login Items",
                          detail: "Turn Tidecomb Server on under System Settings > General > Login Items.")
                SMAppService.openSystemSettingsLoginItems()
            } else {
                showAlert(on ? "Could not turn on Start at Login" : "Could not turn off Start at Login",
                          detail: error.localizedDescription)
            }
        }
        refreshLoginMenuItem()
    }

    /// Asks once whether to start at login. The answer is never assumed: a
    /// login item is a standing change to the user's Mac, so it is a choice
    /// they make. Either answer, or a login item that is already on, ends the
    /// offer for good; the menu item stays for changing it later.
    private func offerLoginItemOnce() {
        guard server != nil, !defaults.bool(forKey: PrefKey.didOfferLoginItem) else { return }
        defaults.set(true, forKey: PrefKey.didOfferLoginItem)
        guard !loginItemEnabled else { return }
        NSApp.activate(ignoringOtherApps: true)
        let alert = NSAlert()
        alert.messageText = "Start Tidecomb Server when you log in?"
        alert.informativeText = "Your libraries stay available to the dashboard and the mobile apps "
            + "after a restart, without opening the app by hand. You can change this any time "
            + "from the menu bar icon."
        alert.addButton(withTitle: "Start at Login")
        alert.addButton(withTitle: "Not Now")
        if alert.runModal() == .alertFirstButtonReturn {
            setLoginItem(true)
        }
    }

    /// A menu-bar (accessory) app has no main menu, and without one the standard
    /// Cmd-C / Cmd-V / Cmd-Z shortcuts do nothing in a text field — which matters
    /// for pasting a token into the settings editor. These items are never shown
    /// in the status menu; they only supply the key equivalents.
    private func installEditMenu() {
        let main = NSMenu()
        let editItem = NSMenuItem()
        main.addItem(editItem)
        let edit = NSMenu(title: "Edit")
        edit.addItem(withTitle: "Undo", action: Selector(("undo:")), keyEquivalent: "z")
        let redo = edit.addItem(withTitle: "Redo", action: Selector(("redo:")), keyEquivalent: "z")
        redo.keyEquivalentModifierMask = [.command, .shift]
        edit.addItem(.separator())
        edit.addItem(withTitle: "Cut", action: #selector(NSText.cut(_:)), keyEquivalent: "x")
        edit.addItem(withTitle: "Copy", action: #selector(NSText.copy(_:)), keyEquivalent: "c")
        edit.addItem(withTitle: "Paste", action: #selector(NSText.paste(_:)), keyEquivalent: "v")
        edit.addItem(withTitle: "Select All", action: #selector(NSText.selectAll(_:)), keyEquivalent: "a")
        editItem.submenu = edit
        NSApp.mainMenu = main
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

    /// `check`, when given, is told once whether the server came up (nil) or why
    /// it did not (its stderr), instead of an early exit quitting the app.
    private func startServer(seed: (user: String, password: String)? = nil,
                             check: ((String?) -> Void)? = nil) {
        startupCheck = check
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
        // The settings file goes on first, then PATH and the seed, so neither of
        // those can be overridden from it (EnvFile.parse refuses both anyway).
        // A line with a syntax error is skipped, not fatal: the file may have
        // been edited by hand, and an unreadable settings line should not stop
        // the server from running.
        let parsed = EnvFile.parse(EnvFile.readText() ?? "")
        for issue in parsed.errors {
            NSLog("Tidecomb: server.env line \(issue.line) ignored: \(issue.message)")
        }
        var env = EnvFile.environment(merging: parsed, into: ProcessInfo.processInfo.environment)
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
                if let check = self.startupCheck {
                    // Still starting after a settings change: report, don't quit.
                    self.startupCheck = nil
                    check(self.collectedServerError())
                    return
                }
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
            if check != nil { confirmStartup() }
        } catch {
            if let check = startupCheck {
                startupCheck = nil
                check("Could not start the server: \(error.localizedDescription)")
            } else {
                presentFatal("Could not start the Tidecomb server:\n\(error.localizedDescription)")
            }
        }
    }

    /// Reports success to `startupCheck` once the server answers. If it exits
    /// first, the termination handler reports the failure instead and
    /// `startupCheck` is already nil here, so this does nothing. A server that is
    /// still running but slow (a big database upgrade) after ~15 s counts as up:
    /// rolling back a healthy server would be worse than waiting.
    ///
    /// `startupCheck` is only ever touched on the main thread; the blocking HTTP
    /// probe runs on a background queue and hops back with its answer.
    private func confirmStartup(attempt: Int = 0) {
        guard startupCheck != nil else { return } // exited, already reported
        let probe = URL(string: "http://127.0.0.1:\(serverPort)/api/version")!
        DispatchQueue.global(qos: .utility).async { [weak self] in
            let up = (try? Data(contentsOf: probe))?.isEmpty == false
            DispatchQueue.main.async {
                guard let self, let check = self.startupCheck else { return }
                if up || attempt >= 60 { // ~15 s at 250 ms
                    self.startupCheck = nil
                    check(nil)
                } else {
                    DispatchQueue.main.asyncAfter(deadline: .now() + 0.25) {
                        self.confirmStartup(attempt: attempt + 1)
                    }
                }
            }
        }
    }

    /// Stops the child. With `completion`, it runs after the process has really
    /// exited: a restart that starts the new server straight away races the old
    /// one for port 8080, and the loser would look like a bad setting.
    private func stopServer(then completion: (() -> Void)? = nil) {
        guard let proc = server, proc.isRunning else {
            server = nil
            completion?()
            return
        }
        proc.terminationHandler = nil
        (proc.standardError as? Pipe)?.fileHandleForReading.readabilityHandler = nil
        proc.terminate()
        server = nil
        guard let completion else { return }
        DispatchQueue.global(qos: .userInitiated).async {
            proc.waitUntilExit()
            DispatchQueue.main.async(execute: completion)
        }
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
    /// "Sam's Mac mini" from Sharing preferences; dns_sd handles uniquing if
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

    @objc private func openAdvancedSettings() {
        if let controller = settingsController {
            controller.present()
            return
        }
        let controller = AdvancedSettingsController(
            initialText: EnvFile.readText() ?? EnvFile.template,
            onSave: { [weak self] text in self?.applyEnvFile(text) },
            onClose: { [weak self] in self?.settingsController = nil })
        settingsController = controller
        controller.present()
    }

    /// Writes the new settings, restarts the server, and puts the old file back
    /// if the server does not come up. The editor only guarantees the file is
    /// well-formed; a value the server rejects (a malformed CIDR in
    /// TIDECOMB_TRUSTED_PROXIES stops startup by design) is only discovered by
    /// starting it, so this is the check that keeps a typo from leaving the app
    /// with a server that will never start.
    private func applyEnvFile(_ text: String) {
        let previous = EnvFile.readText()
        do {
            try EnvFile.write(text)
        } catch {
            showAlert("Could not save the settings.", detail: error.localizedDescription)
            return
        }
        advertiser.stop()
        // Wait for the old server to exit: a new one started at once would race it
        // for the port, and its bind failure would be mistaken for a bad setting.
        stopServer { [weak self] in
            self?.startServer(check: { [weak self] failure in
                guard let self, let failure else { return } // nil: it came up
                self.rollBack(to: previous, failure: failure)
            })
        }
    }

    private func rollBack(to previous: String?, failure: String) {
        var message = "The server did not start with the new settings. The previous settings were restored."
        do {
            try EnvFile.restore(previous)
        } catch {
            message = "The server did not start with the new settings, and the previous settings could not be put back (\(error.localizedDescription)). Fix or delete \(EnvFile.fileURL.path)."
        }
        // The failed process has already exited, so this runs the start
        // synchronously — before the modal alert below, which would otherwise
        // hold the restart behind it.
        advertiser.stop()
        stopServer { [weak self] in self?.startServer() }
        showAlert(message, detail: String(failure.suffix(1200)))
    }

    private func showAlert(_ message: String, detail: String) {
        NSApp.activate(ignoringOtherApps: true)
        let alert = NSAlert()
        alert.messageText = message
        alert.informativeText = detail
        alert.alertStyle = .warning
        alert.runModal()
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
