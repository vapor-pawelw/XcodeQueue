import AppKit
import SwiftUI
import XQCore

/// First-run and reopenable setup in two pages: choose what to set up, then
/// review it and confirm once. Paging (buttons, page dots or a horizontal swipe)
/// only changes the page. Registering a builder, installing integrations and
/// adding the Terminal command happen only from the confirmation button.
struct SetupSheet: View {
    @State private var setup: SetupViewModel
    @State private var advanced = false
    private let originalSettings: GUISettings
    private let isFirstRun: Bool
    private let reviewIntegrations: Bool
    /// `settings` is nil when the user leaves without choosing to use them.
    private let finish: (GUISettings?) -> Void

    init(
        settings: GUISettings, isFirstRun: Bool, reviewIntegrations: Bool = false,
        applied: @escaping @MainActor (GUISettings) -> Void,
        finish: @escaping (GUISettings?) -> Void
    ) {
        let model = SetupViewModel(settings: settings)
        if reviewIntegrations { model.prepareIntegrationReview() }
        model.onApplied = applied
        _setup = State(initialValue: model)
        originalSettings = settings
        self.isFirstRun = isFirstRun
        self.reviewIntegrations = reviewIntegrations
        self.finish = finish
    }

    var body: some View {
        VStack(spacing: 0) {
            header
            Divider()
            ZStack {
                switch setup.page {
                case .choose: ChoosePage(setup: setup, advanced: $advanced)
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
        .interactiveDismissDisabled(setup.isConfirming)
        .task(id: setup.settings) {
            await setup.inspectAgents(debounce: true)
        }
        .onChange(of: setup.page) { _, page in
            if page == .choose && setup.hasRun {
                Task { await setup.inspectAgents() }
            }
        }
        // Reading the queue is safe, so the review always knows whether a builder is still needed.
        .task(id: setup.settings) {
            guard setup.scope != nil, setup.canRunCLI else { return }
            try? await Task.sleep(for: .milliseconds(300))
            if !Task.isCancelled, setup.registration == .unknown { await setup.checkQueue() }
        }
    }

    private var header: some View {
        VStack(alignment: .leading, spacing: 4) {
            if setup.page == .choose && reviewIntegrations {
                Text("Review agent integrations").font(.title2.bold())
                Text("Select the integrations you want to change, then review the files on the next page.")
                    .font(.callout).foregroundStyle(.secondary)
            } else if setup.page == .choose {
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
                .disabled(setup.isConfirming)
                .keyboardShortcut(.cancelAction)
                .accessibilityIdentifier("setup-close")
            if setup.isLastPage, let existing = setup.existingQueueSettings,
               existing != originalSettings, !setup.plannedActions.isEmpty || setup.builderRefusal != nil {
                Button("Use Queue Only", action: openExistingQueue)
                    .help("Open this queue without changing builders or installing anything.")
                    .accessibilityHint("Skips builder changes and all installations.")
                    .accessibilityIdentifier("setup-adopt")
            }
            Spacer()
            Button("Back") { setup.goBack() }
                .disabled(!setup.canGoBack || setup.isConfirming)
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
                    .disabled(setup.isConfirming)
                    .accessibilityIdentifier("setup-continue")
            } else if setup.plannedActions.isEmpty, setup.builderRefusal == nil, let existing = setup.existingQueueSettings {
                let applied = setup.hasRun && setup.queueSetupError == nil && setup.reviewNotice == nil
                Button(applied || existing == originalSettings ? "Done" : "Use Existing Queue", action: openExistingQueue)
                    .keyboardShortcut(.defaultAction)
                    .accessibilityIdentifier("setup-done")
            } else {
                Button(setup.hasRun ? "Try Again" : "Set Up") { [reviewed = setup.terminalStatus, agents = setup.agentSelection] in
                    Task { await setup.confirm(reviewedTerminal: reviewed, reviewedAgents: agents) }
                }
                    .keyboardShortcut(.defaultAction)
                    .buttonStyle(.borderedProminent)
                    .disabled(!setup.canConfirm)
                    .accessibilityIdentifier("setup-confirm")
            }
        }
        .padding()
    }

    private func openExistingQueue() {
        if let current = setup.settingsForAdoption() { finish(current) }
    }
}

// MARK: Choose

private struct ChoosePage: View {
    let setup: SetupViewModel
    @Binding var advanced: Bool

    var body: some View {
        ScrollViewReader { reader in
            choices
                .onChange(of: advanced, initial: true) { _, expanded in
                    if expanded { withAnimation { reader.scrollTo("advanced", anchor: .top) } }
                }
        }
    }

    private var choices: some View {
        @Bindable var setup = setup
        return ScrollView {
            VStack(alignment: .leading, spacing: 10) {
                GroupBox("Repository or worktree") {
                    VStack(alignment: .leading, spacing: 6) {
                        RepositoryField(path: $setup.repositoryPath, identifier: "setup-repository")
                            .buttonStyle(.borderedProminent)
                        ScopeSummary(scope: setup.scope, path: setup.repositoryPath, compact: true)
                    }
                    .padding(4)
                }
                AgentChoices(setup: setup)
                GroupBox("Terminal command") {
                    if setup.terminalStatus.isChoice {
                        Toggle(isOn: $setup.installTerminalCommand) { terminalLabel }
                            .accessibilityIdentifier("setup-terminal")
                            .help("Makes xq available in new Terminal windows. Account integrations include their own copy.")
                    } else {
                        terminalLabel
                            .accessibilityElement(children: .combine)
                            .accessibilityIdentifier("setup-terminal-status")
                    }
                }
                DisclosureGroup(isExpanded: $advanced) {
                    VStack(alignment: .leading, spacing: 8) {
                        BuilderOptions(setup: setup)
                        Divider()
                        ExecutableChooser(
                            path: setup.cliPath, source: setup.cliSource, notice: setup.cliNotice,
                            choose: { setup.useCustomCLI($0) }, useBundled: { setup.useBundledCLI() })
                    }
                    .padding(.vertical, 6)
                } label: {
                    Text("Advanced").accessibilityIdentifier("setup-advanced")
                }
                .id("advanced")
            }
            .toggleStyle(.switch)
            .controlSize(.small)
            .padding(.horizontal)
            .padding(.vertical, 12)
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

private struct BuilderOptions: View {
    @Bindable var setup: SetupViewModel

    var body: some View {
        VStack(alignment: .leading, spacing: 6) {
            switch setup.registration {
            case .unregistered, .registered(.dedicated):
                let fresh = setup.registration == .unregistered
                Picker("Builder", selection: $setup.builderChoice) {
                    Text(fresh ? "One dedicated" : "Keep existing builder").tag(BuilderChoice.dedicated)
                    Text(fresh ? "Two dedicated" : "Add a second builder").tag(BuilderChoice.pool)
                    if fresh { Text("Main worktree").tag(BuilderChoice.mainWorktree) }
                }
                .pickerStyle(.segmented)
                .controlSize(.regular)
                .accessibilityIdentifier("setup-builder")
                Text(setup.builderChoice.explanation).font(.caption).foregroundStyle(.secondary)
            case .registered(.mainWorktree):
                Text("Main worktree registered · Pools require a dedicated builder").font(.subheadline.bold())
                Text(BuilderChoice.mainWorktree.explanation).font(.caption).foregroundStyle(.secondary)
            case .registered(.pool):
                Text("Two dedicated builders registered · Setup keeps both").font(.subheadline.bold())
                Text(BuilderChoice.pool.explanation).font(.caption).foregroundStyle(.secondary)
            case .registered(.unknown): EmptyView()
            case .checking: ProgressView("Reading builder configuration…").controlSize(.small)
            case .unknown: Text("Choose a Git worktree and an available xq to configure builders.").foregroundStyle(.secondary)
            case .unavailable:
                Text("Builder configuration unavailable. See Review for details.").foregroundStyle(.secondary)
            }
            if let reason = setup.builderRefusal {
                HStack {
                    SetupWarning(reason: reason)
                    Spacer(minLength: 4)
                    RefreshQueueButton(setup: setup)
                }
            }
        }
    }
}

private struct SetupWarning: View {
    let reason: String
    @Environment(\.colorScheme) var colorScheme

    var body: some View {
        Label(reason, systemImage: NoticeLevel.warning.symbol)
            .font(.callout)
            .foregroundStyle(NoticeLevel.warning.tint(in: colorScheme))
            .textSelection(.enabled)
    }
}

private struct RefreshQueueButton: View {
    let setup: SetupViewModel

    var body: some View {
        Button("Refresh") { Task { await setup.checkQueue() } }
            .disabled(!setup.canRunCLI || setup.isBusy)
            .help("Reads the queue with xq status. Changes nothing")
            .accessibilityIdentifier("setup-refresh")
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

private struct AgentChoices: View {
    @Bindable var setup: SetupViewModel

    var body: some View {
        // A GroupBox label is exposed as one heading on macOS, swallowing
        // the picker from keyboard and assistive-technology navigation.
        VStack(spacing: 4) {
            HStack {
                Text("Agent integrations")
                    .font(.callout.weight(.medium))
                    .accessibilityAddTraits(.isHeader)
                Spacer()
                Picker("Install for", selection: $setup.agentScope) {
                    ForEach(AgentInstallScope.allCases, id: \.self) { scope in
                        Text(scope.title).tag(scope)
                            .accessibilityIdentifier("setup-scope-\(scope.rawValue)")
                    }
                }
                .labelsHidden()
                .pickerStyle(.segmented)
                .controlSize(.small)
                .fixedSize()
                .accessibilityIdentifier("setup-agent-scope")
            }
            .padding(.leading, 10)
            GroupBox {
                VStack(alignment: .leading, spacing: 8) {
                    HStack(alignment: .top, spacing: 10) {
                        ForEach(AgentClient.allCases) { client in
                            choice(client)
                                .frame(maxWidth: .infinity, alignment: .leading)
                        }
                    }
                    let canMove = AgentClient.allCases.contains { setup.migration(for: $0) != nil }
                    Text(canMove
                         ? "Account integrations work across worktrees without xq on PATH. Moving one backs up its project copy first."
                         : setup.agentScope.explanation)
                        .font(.caption).foregroundStyle(.secondary)
                        .fixedSize(horizontal: false, vertical: true)
                        .accessibilityIdentifier("setup-agent-explanation")
                    if setup.agentScope == .account {
                        if setup.needsWorktreeInspection {
                            Label("This xq couldn’t review the project files. Choose the bundled xq in Advanced or update your custom xq.",
                                  systemImage: "info.circle")
                                .font(.caption).foregroundStyle(.secondary)
                                .accessibilityIdentifier("setup-review-unavailable")
                        }
                        ForEach(AgentClient.allCases) { client in
                            if let detail = setup.accountFiles(for: client)?.worktree?.detail {
                                Label("\(client.displayName) · \(detail)", systemImage: "info.circle")
                                    .font(.caption).foregroundStyle(.secondary).textSelection(.enabled)
                                    .accessibilityIdentifier("setup-review-\(client.rawValue)")
                            }
                        }
                    }
                }
                .padding(4)
            }
        }
    }

    @ViewBuilder private func choice(_ client: AgentClient) -> some View {
        if setup.migration(for: client) != nil {
            Toggle(isOn: Binding(
                get: { setup.isMoving(client) },
                set: { setup.selectMigration(client, selected: $0) }
            )) {
                VStack(alignment: .leading, spacing: 1) {
                    Text(client.displayName)
                    Text(setup.integrationHint(for: client) ?? "Move to account")
                        .font(.caption).foregroundStyle(.secondary)
                }
            }
            .toggleStyle(.checkbox)
            .disabled(setup.checkingAgents)
            .accessibilityIdentifier("setup-migrate-\(client.rawValue)")
            .help("Verify the account integration, then back up and remove only the reviewed XcodeQueue files and hook in this worktree.")
        } else if setup.installedForAccount(client) {
            Label {
                VStack(alignment: .leading, spacing: 1) {
                    Text(client.displayName)
                    Text(setup.integrationHint(for: client) ?? "Installed")
                        .font(.caption).foregroundStyle(.secondary)
                }
            } icon: {
                Image(systemName: "checkmark.circle.fill").foregroundStyle(.green)
            }
            .accessibilityElement(children: .combine)
            .accessibilityIdentifier("setup-installed-\(client.rawValue)")
            .help("Integration files match this copy of xq. Check hook trust in \(client.displayName).")
        } else {
            Toggle(isOn: Binding(
                get: { setup.selectedClients.contains(client) },
                set: { setup.selectClient(client, selected: $0) }
            )) {
                VStack(alignment: .leading, spacing: 1) {
                    Text(client.displayName)
                    if let hint = setup.integrationHint(for: client) {
                        Text(hint).font(.caption).foregroundStyle(.secondary)
                    }
                }
            }
            .toggleStyle(.checkbox)
            .accessibilityIdentifier("setup-client-\(client.rawValue)")
            .help(setup.accountFiles(for: client)?.detail ?? setup.detection(for: client)?.path ?? client.displayName)
        }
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
                if !compact || scope.selectedPath != URL(fileURLWithPath: path, isDirectory: true).standardizedFileURL.path {
                    Label(scope.root, systemImage: scope.kind == .mainWorktree ? "folder" : "folder.badge.gearshape")
                        .font(.callout.monospaced()).textSelection(.enabled)
                        .lineLimit(compact ? 2 : nil).truncationMode(.middle).help(scope.root)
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
            Text("Choose a Git repository or linked worktree for the queue.")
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
                if let error = setup.queueSetupError {
                    SetupFailure(message: error, context: "builder setup", identifier: "setup-builder-error")
                }
                if let reason = setup.builderRefusal {
                    SetupWarning(reason: reason)
                } else if let notice = setup.reviewNotice {
                    SetupWarning(reason: notice)
                }
                let actions = setup.reviewActions
                if !actions.isEmpty {
                    GroupBox(setup.hasRun ? "Still to do" : "Planned changes") {
                        VStack(alignment: .leading, spacing: 10) {
                            ForEach(actions) { action in
                                VStack(alignment: .leading, spacing: 2) {
                                    Label(action.title, systemImage: icon(for: action.kind)).font(.headline)
                                    ForEach(action.details, id: \.self) { detail in
                                        Text(detail).font(.caption).foregroundStyle(.secondary).textSelection(.enabled)
                                            .padding(.leading, 26)
                                    }
                                    if !action.files.isEmpty {
                                        DisclosureGroup("Integration files (\(action.files.count))") {
                                            VStack(alignment: .leading, spacing: 3) {
                                                ForEach(action.files, id: \.self) { path in
                                                    Text(verbatim: path).font(.caption.monospaced()).textSelection(.enabled)
                                                }
                                            }.frame(maxWidth: .infinity, alignment: .leading)
                                        }
                                        .font(.caption).padding(.leading, 26)
                                        .accessibilityIdentifier(filesID(for: action))
                                    }
                                }
                            }
                        }
                        .frame(maxWidth: .infinity, alignment: .leading)
                    }
                } else if !setup.hasRun, setup.builderRefusal == nil, setup.existingQueueSettings != nil {
                    Text("No changes needed. You can use this queue as it is.")
                        .foregroundStyle(.secondary)
                }
                ForEach(setup.plannedNotes, id: \.self) { note in
                    Label(note, systemImage: "info.circle").font(.caption).foregroundStyle(.orange)
                        .textSelection(.enabled)
                }
                if let activity = setup.activity, activity != .checkingQueue {
                    HStack(spacing: 8) { ProgressView().controlSize(.small); Text(progress(activity)) }
                }
                if setup.hasRun && (!setup.finishedOutcomes.isEmpty || setup.terminalOutcome != nil) {
                    Results(setup: setup)
                }
            }
            .padding()
        }
    }

    private func filesID(for action: PlannedAction) -> String {
        if case .agent(let client) = action.kind, setup.isMoving(client) {
            return "setup-migration-files-\(client.rawValue)"
        }
        return "setup-agent-files"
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
        case .settingUpQueue: setup.builderChoice == .pool ? "Setting up two builders…" : "Registering the builder…"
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
            case .unknown:
                Label(setup.cliPath.isEmpty ? "Choose an xq in Advanced." : "Queue not read yet", systemImage: "questionmark.circle")
                    .foregroundStyle(.secondary)
            case .checking: ProgressView("Reading queue…").controlSize(.small)
            case .registered(.pool):
                Label("Two dedicated builders registered", systemImage: "square.stack")
            case .registered(.mainWorktree):
                VStack(alignment: .leading, spacing: 4) {
                    Label("Main worktree registered as the builder", systemImage: "folder")
                    Text(BuilderChoice.mainWorktree.explanation).font(.caption).foregroundStyle(.secondary)
                }
            case .registered(.dedicated):
                Label("One dedicated builder registered", systemImage: "tray")
            case .registered(.unknown(let mode)):
                Label("Unsupported builder mode (\(mode))", systemImage: "questionmark.circle").lineLimit(2)
            case .unregistered:
                Label("No builder registered", systemImage: "tray").foregroundStyle(.secondary)
            case .unavailable(let message):
                SetupFailure(message: message, context: "queue status", identifier: "setup-status-error")
            }
            if setup.queuePaused {
                Text("Paused").font(.callout).foregroundStyle(.secondary)
            }
            Spacer()
            if let message = setup.queueSetupMessage, !message.isEmpty, setup.queueSetupError == nil {
                NoticeDetails(text: message, identifier: "setup-registration-details",
                              context: "registration", title: "Builder registration")
            }
            RefreshQueueButton(setup: setup)
        }
    }
}

private struct SetupFailure: View {
    let message: String
    let context: String
    let identifier: String

    var body: some View {
        HStack {
            Label(message, systemImage: "xmark.octagon.fill")
                .foregroundStyle(.red).lineLimit(4).textSelection(.enabled)
            Spacer(minLength: 0)
            NoticeDetails(text: message, identifier: identifier, context: context)
        }
    }
}

private struct Results: View {
    let setup: SetupViewModel

    var body: some View {
        VStack(alignment: .leading, spacing: 10) {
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
            case .succeeded where outcome.isMigration:
                Label("Using the account integration. Worktree copy removed.", systemImage: "checkmark.circle.fill")
                    .foregroundStyle(.green)
            case .succeeded:
                Label(outcome.changedNothing ? "Already installed. Nothing changed." : "Installed.",
                      systemImage: "checkmark.circle.fill").foregroundStyle(.green)
            case .conflict:
                Label("Conflict. Existing files were preserved.", systemImage: "exclamationmark.triangle.fill").foregroundStyle(.orange)
            case .failed:
                if outcome.isMigration {
                    Label("Couldn’t complete the move. Go back to review the current files.", systemImage: "exclamationmark.triangle.fill")
                        .foregroundStyle(.orange)
                    Text(outcome.stderr).font(.caption).textSelection(.enabled)
                } else if outcome.exitCode == 2, outcome.arguments.contains("--global") {
                    Label("This xq could not install for your account. Choose the bundled xq in Advanced or update your custom xq.",
                          systemImage: "exclamationmark.triangle.fill").foregroundStyle(.orange)
                } else {
                    Label("xq install failed (exit \(outcome.exitCode.map(String.init) ?? "?")).", systemImage: "xmark.octagon.fill").foregroundStyle(.red)
                }
            case .notRun(let message):
                Label(message, systemImage: "xmark.octagon.fill").foregroundStyle(.red).textSelection(.enabled)
            }
            if let backup = outcome.backupPath {
                Text("Backup · \(backup)").font(.caption.monospaced()).textSelection(.enabled)
                    .accessibilityIdentifier("setup-backup-\(outcome.client.rawValue)")
            }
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
