// "Advanced Settings..." — a validated text editor over EnvFile (TC-0185).
//
// A monospaced text area, like the arguments box in Handbrake or Shotcut. Every
// keystroke re-parses the text with EnvFile.parse; Save is disabled while there
// is an error, so the file on disk is always syntactically valid. Whether the
// server accepts the VALUES is not checked here — AppDelegate.applyEnvFile
// restarts the server and rolls the file back if it does not start.

import AppKit

final class AdvancedSettingsController: NSWindowController, NSTextViewDelegate, NSWindowDelegate {
    private let textView: NSTextView
    private let statusLabel = NSTextField(labelWithString: "")
    private let saveButton = NSButton(title: "Save and Restart Server", target: nil, action: nil)
    private let originalText: String

    /// Called with the new text when the user saves. The owner applies it and
    /// reports a failure through its own alert; the window closes either way.
    private let onSave: (String) -> Void
    /// Called when the window goes away, so the owner can drop its reference.
    private let onClose: () -> Void

    init(initialText: String, onSave: @escaping (String) -> Void, onClose: @escaping () -> Void) {
        self.originalText = initialText
        self.onSave = onSave
        self.onClose = onClose

        let scroll = NSTextView.scrollableTextView()
        guard let tv = scroll.documentView as? NSTextView else { fatalError("no text view") }
        textView = tv

        let window = NSWindow(contentRect: NSRect(x: 0, y: 0, width: 640, height: 420),
                              styleMask: [.titled, .closable, .resizable],
                              backing: .buffered, defer: false)
        window.title = "Tidecomb Advanced Settings"
        window.minSize = NSSize(width: 480, height: 300)
        window.isReleasedWhenClosed = false
        super.init(window: window)
        window.delegate = self

        configureTextView(initialText)
        scroll.hasVerticalScroller = true
        scroll.borderType = .bezelBorder
        scroll.translatesAutoresizingMaskIntoConstraints = false

        statusLabel.translatesAutoresizingMaskIntoConstraints = false
        statusLabel.lineBreakMode = .byWordWrapping
        statusLabel.maximumNumberOfLines = 3
        statusLabel.setContentCompressionResistancePriority(.defaultLow, for: .horizontal)

        saveButton.target = self
        saveButton.action = #selector(save)
        saveButton.keyEquivalent = "\r"
        saveButton.translatesAutoresizingMaskIntoConstraints = false

        let cancel = NSButton(title: "Cancel", target: self, action: #selector(cancel))
        cancel.keyEquivalent = "\u{1b}"
        cancel.translatesAutoresizingMaskIntoConstraints = false

        let content = window.contentView!
        [scroll, statusLabel, saveButton, cancel].forEach(content.addSubview)
        NSLayoutConstraint.activate([
            scroll.topAnchor.constraint(equalTo: content.topAnchor, constant: 16),
            scroll.leadingAnchor.constraint(equalTo: content.leadingAnchor, constant: 16),
            scroll.trailingAnchor.constraint(equalTo: content.trailingAnchor, constant: -16),

            statusLabel.topAnchor.constraint(equalTo: scroll.bottomAnchor, constant: 10),
            statusLabel.leadingAnchor.constraint(equalTo: content.leadingAnchor, constant: 16),
            statusLabel.trailingAnchor.constraint(lessThanOrEqualTo: cancel.leadingAnchor, constant: -12),

            saveButton.trailingAnchor.constraint(equalTo: content.trailingAnchor, constant: -16),
            saveButton.bottomAnchor.constraint(equalTo: content.bottomAnchor, constant: -16),
            cancel.trailingAnchor.constraint(equalTo: saveButton.leadingAnchor, constant: -8),
            cancel.centerYAnchor.constraint(equalTo: saveButton.centerYAnchor),

            statusLabel.bottomAnchor.constraint(lessThanOrEqualTo: content.bottomAnchor, constant: -16),
            scroll.bottomAnchor.constraint(equalTo: saveButton.topAnchor, constant: -50),
        ])

        validate()
    }

    @available(*, unavailable)
    required init?(coder: NSCoder) { fatalError("not used") }

    func present() {
        NSApp.activate(ignoringOtherApps: true)
        window?.center()
        window?.makeKeyAndOrderFront(nil)
        window?.makeFirstResponder(textView)
    }

    // MARK: - Text view

    private func configureTextView(_ text: String) {
        textView.string = text
        textView.delegate = self
        textView.font = NSFont.monospacedSystemFont(ofSize: 12, weight: .regular)
        textView.allowsUndo = true
        textView.isRichText = false
        textView.usesFontPanel = false
        // Each of these silently rewrites what the user typed — a curly quote
        // around a token, or an en dash in a CIDR, would make a valid line
        // invalid in a way no one can see. This is a config file, not prose.
        textView.isAutomaticQuoteSubstitutionEnabled = false
        textView.isAutomaticDashSubstitutionEnabled = false
        textView.isAutomaticTextReplacementEnabled = false
        textView.isAutomaticSpellingCorrectionEnabled = false
        textView.isContinuousSpellCheckingEnabled = false
        textView.isGrammarCheckingEnabled = false
        textView.isAutomaticLinkDetectionEnabled = false
        textView.isAutomaticDataDetectionEnabled = false
        textView.smartInsertDeleteEnabled = false
        textView.setAccessibilityLabel("Server settings, one NAME=value per line")
    }

    func textDidChange(_ notification: Notification) { validate() }

    // MARK: - Validation

    private func validate() {
        let text = textView.string
        let parsed = EnvFile.parse(text)

        if let first = parsed.errors.first {
            let more = parsed.errors.count > 1 ? "  (+\(parsed.errors.count - 1) more)" : ""
            statusLabel.stringValue = "Line \(first.line): \(first.message)\(more)"
            statusLabel.textColor = .systemRed
        } else if let first = parsed.warnings.first {
            statusLabel.stringValue = "Line \(first.line): \(first.message)"
            statusLabel.textColor = .systemOrange
        } else {
            let n = parsed.entries.count
            statusLabel.stringValue = n == 0 ? "No settings." : "\(n) setting\(n == 1 ? "" : "s"). Looks good."
            statusLabel.textColor = .secondaryLabelColor
        }
        saveButton.isEnabled = !parsed.hasErrors && text != originalText
    }

    // MARK: - Actions

    @objc private func save() {
        guard !EnvFile.parse(textView.string).hasErrors else { return }
        let text = textView.string
        close()
        onSave(text)
    }

    @objc private func cancel() { close() }

    func windowWillClose(_ notification: Notification) { onClose() }
}
