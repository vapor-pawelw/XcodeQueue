import AppKit
import SwiftUI
import XQCore

/// First-run and reopenable setup in two pages: choose what to set up, then
/// review it and confirm once. Paging (buttons, page dots or a horizontal swipe)
/// only changes the page. Registering a builder, installing integrations and
/// adding the Terminal command happen only from the confirmation button.
struct SetupSheet: View {
    @State private var setup: SetupViewModel
    private let isFirstRun: Bool
    /// `settings` is nil when the user leaves without choosing to use them.
    private let finish: (GUISettings?) -> Void

    init(
        settings: GUISettings, isFirstRun: Bool,
        applied: @escaping @MainActor (GUISettings) -> Void,
        finish: @escaping (GUISettings?) -> Void
    ) {
        let model = SetupViewModel(settings: settings)
        model.onApplied = applied
        _setup = State(initialValue: model)
        self.isFirstRun = isFirstRun
        self.finish = finish
    }

    var body: some View {
        VStack(spacing: 0) {
            header
            Divider()
            ZStack {
                switch setup.page {
                case .choose: ChoosePage(setup: setup)
                case .review: ReviewPage(setup: setup)
                }
            }
            .frame(maxWidth: .infinity, maxHeight: .infinity)
            .id(setup.page)
            .transition(.opacity)
            Divider()
            footer
        }
        .frame(width: 580, height: 460)
        .background(SwipeCatcher(setup: setup))
        .animation(.easeInOut(duration: 0.2), value: setup.page)
        .interactiveDismissDisabled(setup.isBusy)
        // Reading the queue is safe, so the review always knows whether a builder is still needed.
        .task(id: "\(setup.repositoryPath)\n\(setup.cliPath)") {
            guard setup.scope != nil, setup.canRunCLI else { return }
            try? await Task.sleep(for: .milliseconds(300))
            if !Task.isCancelled { await setup.checkQueue() }
        }
    }

    private var header: some View {
        VStack(alignment: .leading, spacing: 4) {
            if setup.page == .choose {
                Text(isFirstRun ? "Welcome to XcodeQueue" : "Set up XcodeQueue").font(.title2.bold())
                Text("Choose a repository for your build queue.")
                    .font(.callout).foregroundStyle(.secondary)
            } else {
                Text(setup.hasRun ? "Setup results" : "Review setup").font(.title2.bold())
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .padding()
    }

    private var footer: some View {
        HStack {
            Button(isFirstRun && !setup.hasRun ? "Skip for Now" : "Close") { finish(nil) }
                .disabled(setup.isBusy)
                .keyboardShortcut(.cancelAction)
                .accessibilityIdentifier("setup-close")
            Spacer()
            Button("Back") { setup.goBack() }
                .disabled(!setup.canGoBack || setup.isBusy)
            HStack(spacing: 0) {
                ForEach(SetupPage.allCases) { page in
                    Button { setup.go(to: page) } label: {
                        Circle().fill(page == setup.page ? Color.accentColor : Color.secondary.opacity(0.45))
                            .frame(width: 7, height: 7)
                            .frame(width: 22, height: 24)
                            .contentShape(Rectangle())
                    }
                    .buttonStyle(.plain)
                    .disabled(setup.isConfirming)
                    .accessibilityLabel("Go to \(page.title)")
                    .accessibilityAddTraits(page == setup.page ? .isSelected : [])
                }
            }
            if !setup.isLastPage {
                Button("Continue") { setup.goForward() }.keyboardShortcut(.defaultAction)
                    .disabled(setup.isBusy)
                    .accessibilityIdentifier("setup-continue")
            } else if setup.plannedActions.isEmpty {
                Button("Done") { finish(setup.settings.isComplete ? setup.settings : nil) }
                    .keyboardShortcut(.defaultAction)
                    .disabled(setup.isBusy)
                    .accessibilityIdentifier("setup-done")
            } else {
                Button(setup.hasRun ? "Try Again" : "Set Up") { Task { await setup.confirm() } }
                    .keyboardShortcut(.defaultAction)
                    .buttonStyle(.borderedProminent)
                    .disabled(!setup.canConfirm)
                    .accessibilityIdentifier("setup-confirm")
            }
        }
        .padding()
    }
}

// MARK: Choose

private struct ChoosePage: View {
    let setup: SetupViewModel

    var body: some View {
        @Bindable var setup = setup
        ScrollView {
            VStack(alignment: .leading, spacing: 12) {
                GroupBox("Repository or worktree") {
                    VStack(alignment: .leading, spacing: 6) {
                        RepositoryField(path: $setup.repositoryPath, identifier: "setup-repository")
                            .buttonStyle(.borderedProminent)
                        ScopeSummary(scope: setup.scope, path: setup.repositoryPath, compact: true)
                    }
                    .padding(4)
                }
                GroupBox("Agent integrations") {
                    VStack(alignment: .leading, spacing: 6) {
                        ForEach(AgentClient.allCases) { client in
                            Toggle(isOn: Binding(
                                get: { setup.selectedClients.contains(client) },
                                set: { if $0 { setup.selectedClients.insert(client) } else { setup.selectedClients.remove(client) } }
                            )) {
                                HStack(spacing: 6) {
                                    Text(client.displayName)
                                    if let detection = setup.detection(for: client) {
                                        Text("Detected").font(.caption).foregroundStyle(.secondary)
                                            .help("Found at \(detection.path)")
                                    }
                                }
                                .frame(maxWidth: .infinity, alignment: .leading)
                            }
                            .accessibilityIdentifier("setup-client-\(client.rawValue)")
                        }
                        Text(setup.detected.isEmpty
                             ? "Installs into the selected worktree."
                             : "Installs into this worktree. Detected agents may still require trust approval.")
                            .font(.caption).foregroundStyle(.secondary)
                    }
                    .padding(4)
                }
                GroupBox("Terminal command") {
                    if setup.terminalStatus.isChoice {
                        Toggle(isOn: $setup.installTerminalCommand) { terminalLabel }
                            .accessibilityIdentifier("setup-terminal")
                            .help("Lets you and your agents run xq from new Terminal windows.")
                    } else {
                        terminalLabel
                            .accessibilityElement(children: .combine)
                            .accessibilityIdentifier("setup-terminal-status")
                    }
                }
                DisclosureGroup("Advanced") {
                    VStack(alignment: .leading, spacing: 8) {
                        ExecutableChooser(
                            path: setup.cliPath, source: setup.cliSource, notice: setup.cliNotice,
                            choose: { setup.useCustomCLI($0) }, useBundled: { setup.useBundledCLI() })
                        Toggle("Register the main worktree instead of a dedicated builder", isOn: $setup.useMainWorktree)
                        if setup.useMainWorktree {
                            Text("Jobs switch the branch of the main checkout. Edit it only when the queue confirms it’s safe.")
                                .font(.caption).foregroundStyle(.secondary)
                        }
                    }
                    .padding(.vertical, 6)
                }
            }
            .toggleStyle(.switch)
            .controlSize(.small)
            .padding()
        }
    }

    private var terminalLabel: some View {
        VStack(alignment: .leading, spacing: 3) {
            Text("Use xq in Terminal")
            TerminalStatusLine(status: setup.terminalStatus,
                               text: setup.terminalStatus.choiceDetail(selected: setup.installTerminalCommand))
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .padding(4)
    }
}

struct TerminalStatusLine: View {
    let status: TerminalCommandStatus
    let text: String
    @Environment(\.colorScheme) private var colorScheme

    var body: some View {
        switch status.command {
        case .current where status.isCurrent:
            label("checkmark.circle.fill", tint: .green)
        case .conflict, .current:
            label(NoticeLevel.warning.symbol, tint: NoticeLevel.warning.tint(in: colorScheme))
        default: Text(text).font(.caption).foregroundStyle(.secondary)
        }
    }

    private func label(_ icon: String, tint: Color) -> some View {
        Label {
            Text(verbatim: text).textSelection(.enabled)
        } icon: {
            Image(systemName: icon).foregroundStyle(tint).accessibilityHidden(true)
        }
        .font(.caption).foregroundStyle(.secondary)
    }
}

private struct ScopeSummary: View {
    let scope: WorktreeScope?
    let path: String
    /// The chosen path is already on screen, so show only what is detected about it.
    var compact = false

    var body: some View {
        if let scope {
            VStack(alignment: .leading, spacing: 2) {
                if !compact {
                    Label(scope.root, systemImage: scope.kind == .mainWorktree ? "folder" : "folder.badge.gearshape")
                        .font(.callout.monospaced()).textSelection(.enabled)
                }
                Text(scope.kind == .mainWorktree ? "Main worktree" : "Linked worktree")
                    .font(.caption).foregroundStyle(.secondary)
                if scope.isSubfolder {
                    Text("You chose a folder inside this worktree. Setup applies to the worktree root.")
                        .font(.caption).foregroundStyle(.orange)
                }
            }
        } else if !path.isEmpty {
            Label("No Git worktree found at this folder. xq will refuse to set it up.", systemImage: "exclamationmark.triangle")
                .font(.caption).foregroundStyle(.orange)
        } else if !compact {
            Text("Choose the repository, or the task worktree you want agents to use.")
                .font(.caption).foregroundStyle(.secondary)
        }
    }
}

// MARK: Review and results

private struct ReviewPage: View {
    let setup: SetupViewModel

    var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 14) {
                GroupBox("Worktree") {
                    ScopeSummary(scope: setup.scope, path: setup.repositoryPath)
                        .frame(maxWidth: .infinity, alignment: .leading)
                }
                QueueLine(setup: setup)
                let actions = setup.plannedActions
                if !actions.isEmpty {
                    GroupBox(setup.hasRun ? "Still to do" : "Confirming will") {
                        VStack(alignment: .leading, spacing: 10) {
                            ForEach(actions) { action in
                                VStack(alignment: .leading, spacing: 2) {
                                    Label(action.title, systemImage: icon(for: action.kind)).font(.headline)
                                    ForEach(action.details, id: \.self) { detail in
                                        Text(detail).font(.caption).foregroundStyle(.secondary).textSelection(.enabled)
                                            .padding(.leading, 26)
                                    }
                                }
                            }
                        }
                        .frame(maxWidth: .infinity, alignment: .leading)
                    }
                } else if !setup.hasRun, case .registered = setup.registration {
                    Text("Everything chosen is already set up.")
                        .foregroundStyle(.secondary)
                }
                ForEach(setup.plannedNotes, id: \.self) { note in
                    Label(note, systemImage: "info.circle").font(.caption).foregroundStyle(.orange)
                        .textSelection(.enabled)
                }
                if let activity = setup.activity, activity != .checkingQueue {
                    HStack(spacing: 8) { ProgressView().controlSize(.small); Text(progress(activity)) }
                }
                if setup.hasRun { Results(setup: setup) }
            }
            .padding()
        }
    }

    private func icon(for kind: PlannedAction.Kind) -> String {
        switch kind {
        case .queue: "tray.full"
        case .agent: "sparkles"
        case .terminal: "terminal"
        }
    }

    private func progress(_ activity: SetupActivity) -> String {
        switch activity {
        case .checkingQueue: "Reading the queue…"
        case .settingUpQueue: "Creating the builder…"
        case .installing(let client): "Adding \(client.displayName) integration…"
        case .settingUpTerminal: "Setting up the Terminal command…"
        }
    }
}

private struct QueueLine: View {
    let setup: SetupViewModel

    var body: some View {
        HStack {
            switch setup.registration {
            case .unknown: Label("Queue not read yet", systemImage: "questionmark.circle").foregroundStyle(.secondary)
            case .checking: ProgressView("Reading queue…").controlSize(.small)
            case .registered(.pool):
                Label("Dedicated builder pool registered", systemImage: "square.stack").foregroundStyle(.secondary)
            case .registered(let mode):
                Label(mode == .mainWorktree ? "Queue ready (main worktree)" : "Queue ready (dedicated builder)",
                      systemImage: "checkmark.circle.fill").foregroundStyle(.green)
            case .unregistered:
                Label("No builder registered", systemImage: "tray").foregroundStyle(.secondary)
            case .unavailable(let message):
                Label(message, systemImage: "xmark.octagon").foregroundStyle(.red).textSelection(.enabled)
            }
            Spacer()
            Button("Refresh") { Task { await setup.checkQueue() } }
                .disabled(!setup.canRunCLI || setup.isBusy)
                .help("Reads the queue with xq status. Changes nothing")
        }
    }
}

private struct Results: View {
    let setup: SetupViewModel

    var body: some View {
        VStack(alignment: .leading, spacing: 10) {
            Text("Results").font(.headline)
            if let error = setup.queueSetupError {
                Label("Builder: \(error)", systemImage: "xmark.octagon.fill").foregroundStyle(.red).textSelection(.enabled)
            } else if let message = setup.queueSetupMessage, !message.isEmpty {
                Label("Builder created", systemImage: "checkmark.circle.fill").foregroundStyle(.green)
                Text(message).font(.caption.monospaced()).foregroundStyle(.secondary).textSelection(.enabled)
            }
            ForEach(setup.finishedOutcomes, id: \.client) { outcome in
                VStack(alignment: .leading, spacing: 4) {
                    Text(outcome.client.displayName).font(.subheadline.bold())
                    OutcomeView(outcome: outcome)
                }
                .padding(10)
                .frame(maxWidth: .infinity, alignment: .leading)
                .background(RoundedRectangle(cornerRadius: 8).fill(.quaternary.opacity(0.5)))
            }
            if let terminal = setup.terminalOutcome { TerminalOutcomeView(outcome: terminal) }
        }
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("setup-results")
    }
}

private struct TerminalOutcomeView: View {
    let outcome: TerminalCommandOutcome

    var body: some View {
        VStack(alignment: .leading, spacing: 4) {
            Text("Terminal").font(.subheadline.bold())
            if outcome.isSuccess {
                Label(outcome.changed.isEmpty ? "Already set up. Nothing changed." : "Set up. Open a new Terminal window to use xq.",
                      systemImage: "checkmark.circle.fill").foregroundStyle(.green)
            } else if let conflict = outcome.conflict {
                Label("Left unchanged. \(conflict)", systemImage: "exclamationmark.triangle.fill").foregroundStyle(.orange)
            }
            ForEach(outcome.errors, id: \.self) { Label($0, systemImage: "xmark.octagon.fill").foregroundStyle(.red) }
            ForEach(outcome.changed, id: \.self) { Text("＋ \($0)").font(.caption.monospaced()) }
            ForEach(outcome.unchanged, id: \.self) { Text("＝ \($0)").font(.caption.monospaced()).foregroundStyle(.secondary) }
            ForEach(outcome.warnings, id: \.self) { Label($0, systemImage: "info.circle").font(.caption).foregroundStyle(.orange) }
            if !outcome.isSuccess {
                Text("The app keeps using its own xq. Fix the issue and try again, or use the Terminal command section in Settings.")
                    .font(.caption).foregroundStyle(.secondary)
            }
        }
        .textSelection(.enabled)
        .padding(10)
        .frame(maxWidth: .infinity, alignment: .leading)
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
