import AppKit
import SwiftUI
import XQCore

/// First-run and reopenable setup: locations, queue registration, agent
/// installation. Paging (buttons, page dots or a horizontal swipe) only changes
/// the page. Registering a builder or installing integrations happens only from
/// the explicitly labelled buttons on the Queue and Agents pages.
struct SetupSheet: View {
    @State private var setup: SetupViewModel
    private let isFirstRun: Bool
    /// `settings` is nil when the user leaves without choosing to use them.
    private let finish: (GUISettings?) -> Void

    init(settings: GUISettings, isFirstRun: Bool, finish: @escaping (GUISettings?) -> Void) {
        _setup = State(initialValue: SetupViewModel(settings: settings))
        self.isFirstRun = isFirstRun
        self.finish = finish
    }

    var body: some View {
        VStack(spacing: 0) {
            header
            Divider()
            ZStack {
                switch setup.page {
                case .locations: LocationsPage(setup: setup)
                case .queue: QueuePage(setup: setup)
                case .agents: AgentsPage(setup: setup)
                }
            }
            .frame(maxWidth: .infinity, maxHeight: .infinity)
            .id(setup.page)
            .transition(.opacity)
            Divider()
            footer
        }
        .frame(width: 640, height: 560)
        .background(SwipeCatcher(setup: setup))
        .animation(.easeInOut(duration: 0.2), value: setup.page)
        .interactiveDismissDisabled(setup.isBusy)
    }

    private var header: some View {
        VStack(alignment: .leading, spacing: 4) {
            Text(isFirstRun ? "Welcome to XcodeQueue" : "Set up XcodeQueue").font(.title2.bold())
            Text("Step \(setup.page.rawValue + 1) of \(SetupPage.allCases.count) · \(setup.page.title). Swipe sideways or use Back and Continue. Moving between pages changes nothing on disk.")
                .font(.callout).foregroundStyle(.secondary)
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .padding()
    }

    private var footer: some View {
        HStack {
            Button(isFirstRun ? "Skip for Now" : "Close") { finish(nil) }
                .disabled(setup.isBusy)
                .help(isFirstRun ? "Leaves everything unchanged. Reopen setup later from the toolbar." : "Close without saving")
            Spacer()
            Button("Back") { setup.goBack() }
                .disabled(!setup.canGoBack)
            HStack(spacing: 6) {
                ForEach(SetupPage.allCases) { page in
                    Circle().fill(page == setup.page ? Color.accentColor : Color.secondary.opacity(0.35))
                        .frame(width: 7, height: 7)
                        .onTapGesture { setup.go(to: page) }
                        .accessibilityLabel("Go to \(page.title)")
                        .accessibilityAddTraits(.isButton)
                }
            }
            if setup.isLastPage {
                Button("Use These Settings") { finish(setup.settings.isComplete ? setup.settings : nil) }
                    .keyboardShortcut(.defaultAction)
                    .disabled(setup.isBusy || !setup.settings.isComplete)
                    .help("Save the xq and repository locations and close")
            } else {
                Button("Continue") { setup.goForward() }.keyboardShortcut(.defaultAction)
            }
        }
        .padding()
    }
}

// MARK: Pages

private struct LocationsPage: View {
    let setup: SetupViewModel

    var body: some View {
        @Bindable var setup = setup
        Form {
            Section("xq executable") {
                PathField(title: "xq executable", path: $setup.cliPath, chooseFiles: true)
                Text(setup.cliPath.isEmpty
                     ? "xq was not found on PATH or in ~/.local/bin, /opt/homebrew/bin or /usr/local/bin. Choose it to continue."
                     : "The app runs this program directly, without a shell.")
                    .font(.caption).foregroundStyle(.secondary)
            }
            Section("Repository or worktree") {
                PathField(title: "Repository or worktree", path: $setup.repositoryPath, chooseFiles: false)
                ScopeSummary(scope: setup.scope, path: setup.repositoryPath)
            }
        }
        .formStyle(.grouped)
    }
}

private struct ScopeSummary: View {
    let scope: WorktreeScope?
    let path: String

    var body: some View {
        if let scope {
            VStack(alignment: .leading, spacing: 2) {
                Label(scope.root, systemImage: scope.kind == .mainWorktree ? "folder" : "folder.badge.gearshape")
                    .font(.callout.monospaced()).textSelection(.enabled)
                Text(scope.kind == .mainWorktree ? "Main worktree" : "Linked worktree")
                    .font(.caption).foregroundStyle(.secondary)
                if scope.isSubfolder {
                    Text("You chose a folder inside this worktree. Setup and installation apply to the worktree root.")
                        .font(.caption).foregroundStyle(.orange)
                }
            }
        } else if !path.isEmpty {
            Label("No Git worktree found at this folder. xq will refuse to set it up.", systemImage: "exclamationmark.triangle")
                .font(.caption).foregroundStyle(.orange)
        } else {
            Text("Choose the repository, or the task worktree you want agents to use.")
                .font(.caption).foregroundStyle(.secondary)
        }
    }
}

private struct QueuePage: View {
    let setup: SetupViewModel
    @State private var confirming: Bool?   // nil none, false dedicated, true main

    var body: some View {
        Form {
            Section("Worktree") { ScopeSummary(scope: setup.scope, path: setup.repositoryPath) }
            Section("Queue status") {
                HStack {
                    registrationLabel
                    Spacer()
                    Button("Check Status") { Task { await setup.checkQueue() } }
                        .disabled(!setup.canRunCLI || setup.isBusy)
                        .help("Reads the queue with xq status. Changes nothing")
                }
            }
            Section {
                Button("Set Up Queue with a Dedicated Builder…") { confirming = false }
                    .disabled(!setup.canRunCLI || setup.isBusy || isRegistered)
                DisclosureGroup("Use the main worktree instead") {
                    Text("Registers this checkout itself as the builder. Jobs switch its branch, so edit it only when the queue says it is safe.")
                        .font(.caption).foregroundStyle(.secondary)
                    Button("Register the Main Worktree…") { confirming = true }
                        .disabled(!setup.canRunCLI || setup.isBusy || isRegistered)
                }
                if let message = setup.queueSetupMessage, !message.isEmpty {
                    Text(message).font(.caption.monospaced()).textSelection(.enabled)
                }
                if let error = setup.queueSetupError {
                    Text(error).foregroundStyle(.red).textSelection(.enabled)
                }
            } header: {
                Text("Register a builder")
            } footer: {
                Text("Nothing is registered unless you choose one of these buttons. Agent integration is a separate step on the next page.")
            }
        }
        .formStyle(.grouped)
        .confirmationDialog(
            confirming == true ? "Register the main worktree as the builder?" : "Create a dedicated builder?",
            isPresented: Binding(get: { confirming != nil }, set: { if !$0 { confirming = nil } }),
            titleVisibility: .visible
        ) {
            let main = confirming == true
            Button(main ? "Run xq init --use-main-worktree" : "Run xq init") {
                confirming = nil
                Task { await setup.setUpQueue(useMainWorktree: main) }
            }
            Button("Cancel", role: .cancel) { confirming = nil }
        } message: {
            Text(confirming == true
                 ? "xq registers \(setup.scope?.root ?? setup.repositoryPath) itself as the builder."
                 : "xq creates a linked builder worktree under ~/.local/share/xcodequeue for \(setup.scope?.root ?? setup.repositoryPath).")
        }
    }

    private var isRegistered: Bool {
        if case .registered = setup.registration { return true }
        return false
    }

    @ViewBuilder private var registrationLabel: some View {
        switch setup.registration {
        case .unknown: Label("Not checked yet", systemImage: "questionmark.circle").foregroundStyle(.secondary)
        case .checking: ProgressView().controlSize(.small)
        case .registered(let mode):
            Label(mode == .mainWorktree ? "Registered (main worktree)" : "Registered (dedicated builder)",
                  systemImage: "checkmark.circle.fill").foregroundStyle(.green)
        case .unregistered:
            Label("This repository has no builder yet", systemImage: "exclamationmark.circle").foregroundStyle(.orange)
        case .unavailable(let message):
            Label(message, systemImage: "xmark.octagon").foregroundStyle(.red).textSelection(.enabled)
        }
    }
}

private struct AgentsPage: View {
    let setup: SetupViewModel

    var body: some View {
        @Bindable var setup = setup
        ScrollView {
            VStack(alignment: .leading, spacing: 14) {
                GroupBox("Install into") {
                    ScopeSummary(scope: setup.scope, path: setup.repositoryPath)
                        .frame(maxWidth: .infinity, alignment: .leading)
                }
                Text("Installs the shared skill and project hooks inside this worktree only. Global agent configuration is never edited. A detected client is only a suggestion. It does not prove the hooks are active.")
                    .font(.caption).foregroundStyle(.secondary)
                ForEach(AgentClient.allCases) { client in
                    ClientRow(setup: setup, client: client)
                }
                HStack {
                    Button("Detect Again") { setup.redetectClients() }
                        .help("Looks for the programs on disk. Runs nothing")
                    Spacer()
                    Button(installLabel) { Task { await setup.installSelected() } }
                        .disabled(setup.selectedClients.isEmpty || !setup.canRunCLI || setup.isBusy)
                        .buttonStyle(.borderedProminent)
                }
            }
            .padding()
        }
    }

    private var installLabel: String {
        let n = setup.selectedClients.count
        return n == 1 ? "Install for 1 Client" : "Install for \(n) Clients"
    }
}

private struct ClientRow: View {
    let setup: SetupViewModel
    let client: AgentClient

    var body: some View {
        let detection = setup.detection(for: client)
        let outcome = setup.outcomes[client]
        VStack(alignment: .leading, spacing: 6) {
            HStack {
                Toggle(isOn: Binding(
                    get: { setup.selectedClients.contains(client) },
                    set: { if $0 { setup.selectedClients.insert(client) } else { setup.selectedClients.remove(client) } }
                )) {
                    VStack(alignment: .leading) {
                        Text(client.displayName).font(.headline)
                        if let detection {
                            Text("Found \(detection.path)").font(.caption.monospaced())
                                .foregroundStyle(.secondary).lineLimit(1).truncationMode(.middle)
                        } else {
                            Text("Not found. You can still install its integration.").font(.caption).foregroundStyle(.secondary)
                        }
                    }
                }
                Spacer()
                if case .installing(let c)? = setup.activity, c == client { ProgressView().controlSize(.small) }
                Button(outcome == nil ? "Install" : "Run Again") { Task { await setup.install(client) } }
                    .disabled(!setup.canRunCLI || setup.isBusy)
            }
            if let outcome { OutcomeView(outcome: outcome) }
        }
        .padding(10)
        .background(RoundedRectangle(cornerRadius: 8).fill(.quaternary.opacity(0.5)))
    }
}

private struct OutcomeView: View {
    let outcome: InstallOutcome

    var body: some View {
        VStack(alignment: .leading, spacing: 4) {
            switch outcome.state {
            case .succeeded:
                Label(outcome.changedNothing ? "Already installed. Nothing changed." : "Installed.",
                      systemImage: "checkmark.circle.fill").foregroundStyle(.green)
            case .conflict:
                Label("Conflict. Existing files were preserved.", systemImage: "exclamationmark.triangle.fill").foregroundStyle(.orange)
            case .failed:
                Label("xq install failed (exit \(outcome.exitCode.map(String.init) ?? "?")).", systemImage: "xmark.octagon.fill").foregroundStyle(.red)
            case .notRun(let message):
                Label(message, systemImage: "xmark.octagon.fill").foregroundStyle(.red).textSelection(.enabled)
            }
            ForEach(outcome.changed, id: \.self) { Text("＋ \($0)").font(.caption.monospaced()).textSelection(.enabled) }
            ForEach(outcome.unchanged, id: \.self) { Text("＝ \($0) (unchanged)").font(.caption.monospaced()).foregroundStyle(.secondary).textSelection(.enabled) }
            ForEach(outcome.conflicts, id: \.path) { conflict in
                VStack(alignment: .leading, spacing: 2) {
                    Text("\(conflict.path): \(conflict.reason)").font(.caption.monospaced()).textSelection(.enabled)
                    if !conflict.resolution.isEmpty {
                        Text(conflict.resolution).font(.caption).foregroundStyle(.secondary).textSelection(.enabled)
                    }
                }.foregroundStyle(.orange)
            }
            if outcome.trustDeferred {
                Text("Resolve the issues above and run again before following the trust steps.").font(.caption).foregroundStyle(.secondary)
            }
            ForEach(outcome.trustSteps, id: \.self) { step in
                Label(step, systemImage: "lock.shield").font(.caption).textSelection(.enabled)
            }
            DisclosureGroup("Full xq output") {
                // Scrolls sideways itself, so a horizontal swipe here never turns the page.
                ScrollView([.horizontal, .vertical]) {
                    Text(rawOutput).font(.caption.monospaced()).textSelection(.enabled)
                        .fixedSize(horizontal: true, vertical: true)
                        .frame(maxWidth: .infinity, alignment: .leading)
                }
                .frame(maxHeight: 140)
            }.font(.caption)
        }
    }

    private var rawOutput: String {
        var text = "$ xq \(outcome.arguments.joined(separator: " "))"
        if let code = outcome.exitCode { text += "  (exit \(code))" }
        if !outcome.stdout.isEmpty { text += "\n--- stdout ---\n\(outcome.stdout)" }
        if !outcome.stderr.isEmpty { text += "\n--- stderr ---\n\(outcome.stderr)" }
        return text
    }
}

// MARK: Horizontal swipe

/// Watches scroll events for the sheet's window and turns a horizontal
/// two-finger swipe into a page change. It ignores gestures that start over an
/// editable text field or over content that scrolls sideways (the raw xq
/// output), so those keep their own scrolling.
struct SwipeCatcher: NSViewRepresentable {
    let setup: SetupViewModel

    func makeNSView(context: Context) -> NSView {
        let view = CatcherView()
        view.setup = setup
        return view
    }

    func updateNSView(_ nsView: NSView, context: Context) { (nsView as? CatcherView)?.setup = setup }

    final class CatcherView: NSView {
        var setup: SetupViewModel?
        private var monitor: Any?

        override func viewDidMoveToWindow() {
            super.viewDidMoveToWindow()
            if let monitor { NSEvent.removeMonitor(monitor); self.monitor = nil }
            guard window != nil else { return }
            monitor = NSEvent.addLocalMonitorForEvents(matching: .scrollWheel) { [weak self] event in
                // Local monitors run on the main thread; NSEvent itself is not Sendable.
                nonisolated(unsafe) let event = event
                let consumed = MainActor.assumeIsolated { self?.consumes(event) ?? false }
                return consumed ? nil : event
            }
        }

        /// True when the event was turned into page navigation and should be swallowed.
        private func consumes(_ event: NSEvent) -> Bool {
            guard let setup, let window, event.window === window else { return false }
            // Deltas are already in the direction the content moves, so undo
            // natural scrolling to get the finger direction.
            let finger = event.isDirectionInvertedFromDevice ? event.scrollingDeltaX : -event.scrollingDeltaX
            let (editable, sideways) = classify(event, in: window)
            let consumed = setup.handleScroll(SwipeRecognizer.Event(
                fingerDeltaX: finger, deltaY: event.scrollingDeltaY, phase: Self.phase(event),
                isMomentum: event.momentumPhase != [], timestamp: event.timestamp,
                overEditableText: editable, overHorizontallyScrollableContent: sideways))
            return consumed
        }

        private static func phase(_ event: NSEvent) -> SwipeRecognizer.Phase {
            if event.phase.contains(.began) || event.phase.contains(.mayBegin) { return .began }
            if event.phase.contains(.ended) { return .ended }
            if event.phase.contains(.cancelled) { return .cancelled }
            if event.phase.contains(.changed) { return .changed }
            return .none
        }

        private func classify(_ event: NSEvent, in window: NSWindow) -> (editable: Bool, sideways: Bool) {
            guard let hit = window.contentView?.superview?.hitTest(event.locationInWindow) else { return (false, false) }
            var editable = false, sideways = false
            var view: NSView? = hit
            while let v = view {
                if let text = v as? NSTextView, text.isEditable { editable = true }
                if let field = v as? NSTextField, field.isEditable { editable = true }
                if let scroll = v as? NSScrollView, let document = scroll.documentView,
                   document.frame.width > scroll.contentView.bounds.width + 1 { sideways = true }
                view = v.superview
            }
            return (editable, sideways)
        }
    }
}
