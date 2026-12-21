import SwiftUI
import XQCore

struct ContentView: View {
    @Bindable var model: QueueViewModel
    let terminal: TerminalCommandModel
    @Binding var setupPresentation: SetupPresentation?
    @Binding var settingsPresented: Bool
    @State private var recentRepositories: [RecentRepository] = []
    @State private var choosingRepository = false
    @State private var showingReport = false
    @State private var openError: String?
    @State private var worktreeAgents: [AgentClient] = []

    var body: some View {
        let diagnostic = model.diagnosticError.map(QueueDiagnostic.init(error:))
        VStack(spacing: 0) {
            if let snapshot = model.snapshot {
                configuredQueue(snapshot, diagnostic: diagnostic)
            } else {
                notices(diagnostic)
                switch model.screen {
                case .reading:
                    ProgressView("Reading queue…").frame(maxWidth: .infinity, maxHeight: .infinity)
                case .needsSetup(let reason):
                    SetupEmptyState(reason: reason, repository: model.settings.repositoryPath, openSetup: openSetup)
                        .disabled(!canChooseRepository)
                case .unavailable, .queue:
                    Spacer(minLength: 0)
                }
            }
        }
        .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .top)
        .background {
            EditSafetyAnnouncements(safety: model.editSafety,
                                    disconnected: model.snapshot != nil && diagnostic != nil)
                .accessibilityHidden(true)
        }
        .toolbar {
            ControlsToolbar(model: model, recovery: diagnostic?.repair, openSetup: openSetup,
                            repositories: repositoryActions, showReport: reportAction)
        }
        .focusedSceneValue(\.queueForRefresh, refreshTarget(diagnostic: diagnostic))
        .focusedSceneValue(\.repositoryActions, repositoryActions)
        .focusedSceneValue(\.diagnosticReport, reportAction)
        .onChange(of: model.settings) { showingReport = false }
        .onChange(of: model.settings.repositoryPath, initial: true) { _, path in
            recentRepositories = RecentRepository.load(current: path)
        }
        .task(id: model.settings.repositoryPath) {
            let path = model.settings.repositoryPath
            worktreeAgents = []
            guard !path.isEmpty, setupPresentation == nil else { return }
            let clients = await AgentClient.worktreeClients(at: path)
            guard !Task.isCancelled, setupPresentation == nil, model.settings.repositoryPath == path else { return }
            worktreeAgents = clients
        }
        .alert("Can’t open repository", isPresented: Binding(
            get: { openError != nil }, set: { if !$0 { openError = nil } })
        ) {} message: { Text(openError ?? "") }
        .task {
            terminal.refresh()
            // Only an unconfigured launch is offered setup. Launches that inject
            // the CLI or repository, saved settings and running jobs never are.
            if OnboardingPreference.shouldPresentFirstRun(
                settings: model.settings, hasActiveJob: model.activeJob != nil) {
                setupPresentation = SetupPresentation(isFirstRun: true)
            }
        }
        .sheet(item: $setupPresentation) { presentation in
            SetupSheet(settings: model.settings, isFirstRun: presentation.isFirstRun,
                       reviewIntegrations: presentation.reviewIntegrations) { applied in
                // A confirmed setup takes effect at once: remember the choices and
                // read the queue again while the results are still on screen.
                OnboardingPreference.markDismissed()
                applySettings(applied)
                terminal.refresh()
            } finish: { chosen in
                OnboardingPreference.markDismissed()
                if let chosen, chosen != model.settings { applySettings(chosen) }
                terminal.refresh()
                setupPresentation = nil
            }
        }
        .sheet(isPresented: cleanupSheetBinding) { CleanupSheet(model: model) }
        .sheet(isPresented: $showingReport) {
            DiagnosticReportSheet(model: model, terminal: terminal.status)
        }
        .sheet(item: confirmBinding) { confirmation in
            QueueConfirmationSheet(confirmation: confirmation,
                                   isWorking: model.actionInFlight,
                                   keepRunning: model.dismissConfirmation) {
                Task { await model.confirm(confirmation) }
            }
        }
    }

    private func configuredQueue(_ snapshot: QueueSnapshot, diagnostic: QueueDiagnostic?) -> some View {
        NavigationSplitView {
            JobSidebar(model: model)
                .id(snapshot.worktreePath)
                .navigationSplitViewColumnWidth(min: 280, ideal: 320)
        } detail: {
            VStack(spacing: 0) {
                notices(diagnostic)
                if let safety = model.editSafety {
                    BuilderHeader(builder: snapshot.status.builder, safety: safety, paused: snapshot.status.paused,
                                  slots: snapshot.status.builders, dispatchHeld: snapshot.status.dispatchHeld == true)
                }
                if let job = model.selectedJob, let output = model.selectedJobOutput {
                    JobDetail(model: model, job: job, output: output).id(job.id)
                } else if snapshot.status.jobs.isEmpty {
                    ContentUnavailableView {
                        Label(snapshot.status.historyNotice == nil ? "No jobs yet" : "No active or queued jobs",
                              systemImage: "tray")
                    } description: {
                        if model.connectionError == nil && snapshot.status.builder.health == .healthy {
                            Text("Submit a build through an agent or use `xq run -- <command>` from your worktree.")
                        }
                    }
                    .frame(maxWidth: .infinity, maxHeight: .infinity)
                    .accessibilityIdentifier("empty-queue")
                } else {
                    ContentUnavailableView("Select a job", systemImage: "list.bullet.rectangle")
                        .frame(maxWidth: .infinity, maxHeight: .infinity)
                }
            }
            .accessibilityElement(children: .contain)
            .accessibilityIdentifier(model.settings.cliSource == .bundled && diagnostic == nil
                                     ? "queue-using-bundled-xq" : "queue-builder-status")
            .navigationTitle(URL(fileURLWithPath: snapshot.worktreePath, isDirectory: true).lastPathComponent)
            .navigationSubtitle(model.isMainWorktree ? "Main worktree builder" : (model.isPool ? "Dedicated builder pool" : ""))
        }
    }

    private func refreshTarget(diagnostic: QueueDiagnostic?) -> QueueViewModel? {
        guard !showingReport, setupPresentation == nil, model.cleanup == .idle, model.pendingConfirmation == nil,
              model.status != nil || diagnostic?.repair == .retry || model.canRetryFullHistory else { return nil }
        return model
    }

    @ViewBuilder
    private func notices(_ diagnostic: QueueDiagnostic?) -> some View {
        // A missing or outdated Terminal command is precisely when a project
        // hook may fail. Its repair must not hide the independent account move.
        let suggestMove = !worktreeAgents.isEmpty && model.snapshot != nil && diagnostic == nil
            && model.actionError == nil
        if diagnostic != nil || terminal.needsRestore || model.actionError != nil || suggestMove {
            VStack(spacing: 6) {
                if let diagnostic {
                    DiagnosticBanner(
                        diagnostic: diagnostic, hasStale: model.snapshot != nil,
                        isRefreshing: model.isRefreshing, canChooseRepository: canChooseRepository,
                        chooseRepository: chooseRepository,
                        openSetup: openSetup, refresh: { Task { await model.refresh() } })
                }
                if terminal.needsRestore { TerminalBanner(terminal: terminal) }
                if suggestMove {
                    let names = worktreeAgents.map(\.displayName).joined(separator: ", ")
                    Notice(.information, title: "Worktree integration found for \(names)",
                           message: "An account install works across worktrees without xq on PATH.") {
                        Button("Review…") {
                            guard canChooseRepository else { return }
                            worktreeAgents = []
                            setupPresentation = SetupPresentation(isFirstRun: false, reviewIntegrations: true)
                        }
                        .disabled(!canChooseRepository)
                        .accessibilityIdentifier("review-worktree-agents")
                        Button("Not Now") { worktreeAgents = [] }
                            .accessibilityIdentifier("dismiss-worktree-agents")
                    }
                }
                if let message = model.actionError {
                    Notice(.failure, title: model.actionErrorTitle, details: message,
                           detailsID: "queue-action-details", detailsContext: "queue action failure") {
                        Button("Dismiss") { model.clearActionError() }
                            .accessibilityIdentifier("dismiss-queue-action")
                    }
                }
            }
            .padding(.horizontal, 12)
            .padding(.top, 8)
        }
    }

    private func openSetup() {
        guard canChooseRepository else { return }
        worktreeAgents = []
        setupPresentation = SetupPresentation(isFirstRun: false)
    }

    private var canChooseRepository: Bool {
        !showingReport && !settingsPresented && setupPresentation == nil && !choosingRepository && openError == nil
            && !terminal.isWorking && model.canSwitchRepository
    }

    private var reportAction: (() -> Void)? {
        guard !showingReport, setupPresentation == nil, model.cleanup == .idle,
              model.pendingConfirmation == nil, !choosingRepository, openError == nil else { return nil }
        return { showingReport = true }
    }

    private var repositoryActions: RepositoryActions? {
        guard canChooseRepository else { return nil }
        return RepositoryActions(recent: recentRepositories, choose: chooseRepository,
                                 open: openRepository, clear: clearRecentRepositories)
    }

    private func chooseRepository() {
        guard canChooseRepository else { return }
        choosingRepository = true
        let path = RepositoryField.pickDirectory()
        choosingRepository = false
        if let path { openRepository(path) }
    }

    private func openRepository(_ path: String) {
        // The native panel runs a nested event loop. Check the live guard again.
        guard canChooseRepository else { return }
        do { try model.openRepository(at: path) }
        catch { openError = error.localizedDescription }
    }

    private func clearRecentRepositories() {
        guard canChooseRepository else { return }
        RecentRepository.clear()
        recentRepositories.removeAll()
    }

    private func applySettings(_ chosen: GUISettings) {
        model.updateSettings(chosen.save(replacing: model.settings))
    }

    private var cleanupSheetBinding: Binding<Bool> {
        Binding(get: { model.cleanup != .idle }, set: { if !$0 { model.dismissCleanup() } })
    }
    private var confirmBinding: Binding<PendingConfirmation?> {
        Binding(get: { model.pendingConfirmation }, set: { if $0 == nil { model.dismissConfirmation() } })
    }
}

private struct QueueConfirmationSheet: View {
    let confirmation: PendingConfirmation
    let isWorking: Bool
    let keepRunning: () -> Void
    let confirm: () -> Void

    private var pauses: Bool { confirmation.action == .abortAndPause || targetsCurrentJob }
    private var targetsCurrentJob: Bool { confirmation.action == .abortCurrentAndPause }
    private var queued: Bool { confirmation.action == .cancelQueuedWithoutGuard }

    private var explanation: String {
        switch confirmation.action {
        case .cancelActive:
            "xq asks this build to stop and restores its builder checkout."
        case .cancelQueuedWithoutGuard:
            "This version of xq can’t limit cancellation to queued jobs. If this job starts before xq handles the request, cancelling it will interrupt the build."
        case .abortAndPause:
            "This pauses dispatch and requests cancellation of this build if it is still active. Queued jobs stay in order. Edit the checkout after xq verifies restoration."
        case .abortCurrentAndPause:
            "This version of xq pauses dispatch and requests cancellation of whichever build is active when the command runs. Queued jobs stay in order. Edit the checkout after xq verifies restoration."
        }
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 10) {
            Text(pauses ? "Cancel and pause?" : queued ? "Cancel the queued job?" : "Cancel the active job?")
                .font(.headline)
            Text("Job shown: \(confirmation.jobID)").font(.callout.monospaced())
            Text(explanation)
            HStack {
                Spacer()
                Button(queued ? "Keep Job" : "Keep Running", role: .cancel, action: keepRunning)
                    .keyboardShortcut(.cancelAction)
                    .accessibilityIdentifier("keep-running")
                Button(targetsCurrentJob ? "Cancel Current Job and Pause" : pauses ? "Cancel Job and Pause" : "Cancel Job",
                       role: .destructive, action: confirm)
                    .disabled(isWorking)
                    .accessibilityIdentifier("confirm-queue-action")
            }
            .padding(.top, 6)
        }
        .padding(20)
        .frame(width: 420)
    }
}

struct ControlsToolbar: ToolbarContent {
    let model: QueueViewModel
    let recovery: QueueDiagnostic.Repair?
    let openSetup: () -> Void
    let repositories: RepositoryActions?
    let showReport: (() -> Void)?

    var body: some ToolbarContent {
        ToolbarItemGroup {
            if let snapshot = model.snapshot {
                let dispatch = QueueDispatchControls(model)
                if recovery == nil {
                    if snapshot.status.paused {
                        Button { Task { await dispatch.resume() } } label: {
                            Label("Resume", systemImage: "play.fill").labelStyle(.titleAndIcon)
                        }
                            .accessibilityIdentifier("queue-resume")
                            .disabled(!model.canResume)
                            .help("Resume dispatching queued jobs")
                    } else {
                        Button { Task { await dispatch.pause() } } label: {
                            Label("Pause", systemImage: "pause.fill").labelStyle(.titleAndIcon)
                        }
                            .accessibilityIdentifier("queue-pause")
                            .disabled(!model.canPause)
                            .help("Pause dispatch. Active jobs finish normally")
                    }
                    if model.isMainWorktree && model.canAbortAndPause {
                        Button(role: .destructive, action: dispatch.requestAbortAndPause) {
                            Label("Cancel and Pause…", systemImage: "stop.circle").labelStyle(.titleAndIcon)
                        }
                        .accessibilityIdentifier("queue-cancel-and-pause")
                        .disabled(model.actionInFlight)
                        .help("Cancel the active job and pause so you can edit the main worktree")
                    }
                }
                Menu {
                    RepositoryMenuItems(actions: repositories)
                    if recovery != .setup {
                        Divider()
                        Button("Set Up Queue and Agents…") {
                            if dispatch.isCurrent { openSetup() }
                        }.disabled(repositories == nil)
                    }
                    if recovery == nil {
                        if !model.isMainWorktree && model.canAbortAndPause {
                            Button("Cancel and Pause…", action: dispatch.requestAbortAndPause)
                                .disabled(model.actionInFlight)
                        }
                        if model.isDedicated {
                            Button(model.isPool ? "Clean Builders…" : "Clean Builder…") { Task { await model.previewCleanup() } }
                        }
                    }
                    Divider()
                    Button("Copy Repository Path") { Pasteboard.copy(snapshot.worktreePath) }
                    if !model.isPool && snapshot.status.builder.path != snapshot.worktreePath {
                        Button("Copy Builder Path") { Pasteboard.copy(snapshot.status.builder.path) }
                    }
                    Divider()
                    DiagnosticReportItem(show: showReport)
                } label: { Label("More", systemImage: "ellipsis.circle") }
                .accessibilityIdentifier("more-menu")
            }
            if recovery != .settings {
                SettingsLink { Label("Settings", systemImage: "gearshape") }
                    .accessibilityIdentifier("open-settings")
            }
        }
    }
}

/// A repository that has nothing to show yet because setup has not happened:
/// no diagnostic, one action.
struct SetupEmptyState: View {
    let reason: QueueScreen.SetupReason
    let repository: String
    let openSetup: () -> Void

    var body: some View {
        ContentUnavailableView {
            Label(reason.title, systemImage: "tray.full")
        } description: {
            VStack(spacing: 6) {
                Text(reason.message)
                if !repository.isEmpty {
                    Text(repository).font(.caption.monospaced()).textSelection(.enabled)
                        .lineLimit(1).truncationMode(.middle)
                }
            }
        } actions: {
            Button("Set Up…", action: openSetup)
                .buttonStyle(.borderedProminent)
                .controlSize(.large)
                .accessibilityIdentifier("empty-setup")
        }
        .frame(maxWidth: .infinity, maxHeight: .infinity)
    }
}

struct DiagnosticBanner: View {
    let diagnostic: QueueDiagnostic
    let hasStale: Bool
    let isRefreshing: Bool
    let canChooseRepository: Bool
    let chooseRepository: () -> Void
    let openSetup: () -> Void
    let refresh: () -> Void

    var body: some View {
        let explanation = [diagnostic.explanation, hasStale ? "Showing the last known queue. Edit safety is unverified." : nil]
            .compactMap { $0 }.joined(separator: "\n")
        Notice(.warning, title: diagnostic.title, message: explanation.isEmpty ? nil : explanation,
               details: diagnostic.details) {
            switch diagnostic.repair {
            case .chooseRepository: Button("Choose Repository…", action: chooseRepository).disabled(!canChooseRepository)
            case .setup: Button("Set Up…", action: openSetup).disabled(!canChooseRepository)
            case .settings: SettingsLink { Text("Open Settings") }
            case .retry: Button("Retry", action: refresh).disabled(isRefreshing)
            }
        }
        .accessibilityIdentifier("queue-diagnostic")
    }
}

/// Recovery for a Terminal command that XcodeQueue previously set up.
struct TerminalBanner: View {
    let terminal: TerminalCommandModel

    var body: some View {
        let failure = terminal.lastOutcome.flatMap { $0.isSuccess ? nil : $0 }
        let details = failure.map { ($0.errors + [$0.conflict].compactMap { $0 }).joined(separator: "\n") }
        Notice(failure == nil ? .warning : .failure, title: terminal.summary,
               details: details?.isEmpty == false ? details : nil,
               detailsID: "terminal-repair-details", detailsContext: "Terminal repair") {
            Button(terminal.actionTitle) { [reviewed = terminal.status] in
                Task { await terminal.install(reviewed: reviewed) }
            }
                .disabled(terminal.isWorking)
                .accessibilityIdentifier("terminal-restore")
        }
    }
}

struct SetupPresentation: Identifiable {
    let id = UUID()
    let isFirstRun: Bool
    var reviewIntegrations = false
}
