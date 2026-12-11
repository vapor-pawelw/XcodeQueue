import SwiftUI
import XQCore

struct ContentView: View {
    @Bindable var model: QueueViewModel
    let terminal: TerminalCommandModel
    @State private var setupPresentation: SetupPresentation?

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
                case .unavailable, .queue:
                    Spacer(minLength: 0)
                }
            }
        }
        .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .top)
        .toolbar {
            ControlsToolbar(model: model, recovery: diagnostic?.repair, openSetup: openSetup)
        }
        .focusedSceneValue(\.queueForRefresh, refreshTarget(diagnostic: diagnostic))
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
            SetupSheet(settings: model.settings, isFirstRun: presentation.isFirstRun) { applied in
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
        .confirmationDialog(confirmTitle, isPresented: confirmBinding, titleVisibility: .visible) {
            switch model.pendingConfirmation {
            case .abortAndPause?:
                Button("Cancel Job and Pause", role: .destructive) { Task { await model.confirmAbortAndPause() } }
            case .cancelActive(let jobID)?:
                // `jobID` is captured here, while the dialog is presented. The
                // binding clears pendingConfirmation before this Task runs.
                Button("Cancel Job", role: .destructive) { Task { await model.confirmCancelActive(jobID: jobID) } }
            case nil: EmptyView()
            }
            Button("Keep Running", role: .cancel) { model.dismissConfirmation() }
        } message: {
            Text(confirmMessage)
        }
    }

    private func configuredQueue(_ snapshot: QueueSnapshot, diagnostic: QueueDiagnostic?) -> some View {
        NavigationSplitView {
            JobSidebar(model: model)
                .navigationSplitViewColumnWidth(min: 280, ideal: 320)
        } detail: {
            VStack(spacing: 0) {
                notices(diagnostic)
                if let safety = model.editSafety {
                    BuilderHeader(builder: snapshot.status.builder, safety: safety, paused: snapshot.status.paused)
                }
                if let job = model.selectedJob, let output = model.selectedJobOutput {
                    JobDetail(model: model, job: job, output: output).id(job.id)
                } else if snapshot.status.jobs.isEmpty {
                    ContentUnavailableView {
                        Label("No jobs yet", systemImage: "tray")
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
            .navigationTitle(URL(fileURLWithPath: snapshot.worktreePath).lastPathComponent)
            .navigationSubtitle(model.isMainWorktree ? "Main worktree builder" : "")
        }
    }

    private func refreshTarget(diagnostic: QueueDiagnostic?) -> QueueViewModel? {
        guard setupPresentation == nil, model.cleanup == .idle, model.pendingConfirmation == nil,
              model.status != nil || diagnostic?.repair == .retry else { return nil }
        return model
    }

    @ViewBuilder
    private func notices(_ diagnostic: QueueDiagnostic?) -> some View {
        if diagnostic != nil || terminal.needsRestore || model.actionError != nil {
            VStack(spacing: 6) {
                if let diagnostic {
                    DiagnosticBanner(
                        diagnostic: diagnostic, hasStale: model.snapshot != nil,
                        isRefreshing: model.isRefreshing, chooseRepository: chooseRepository,
                        openSetup: openSetup, refresh: { Task { await model.refresh() } })
                }
                if terminal.needsRestore { TerminalBanner(terminal: terminal) }
                if let message = model.actionError {
                    Notice(.failure, title: "Queue action failed", details: message,
                           detailsID: "queue-action-details") {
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
        setupPresentation = SetupPresentation(isFirstRun: false)
    }

    private func chooseRepository() {
        guard let path = RepositoryField.pickDirectory() else { return }
        var chosen = model.settings
        chosen.repositoryPath = path
        applySettings(chosen)
    }

    private func applySettings(_ chosen: GUISettings) {
        chosen.save()
        model.updateSettings(chosen)
    }

    private var cleanupSheetBinding: Binding<Bool> {
        Binding(get: { model.cleanup != .idle }, set: { if !$0 { model.dismissCleanup() } })
    }
    private var confirmBinding: Binding<Bool> {
        Binding(get: { model.pendingConfirmation != nil }, set: { if !$0 { model.dismissConfirmation() } })
    }
    private var confirmTitle: String {
        model.pendingConfirmation == .abortAndPause ? "Cancel the active job and pause?" : "Cancel the active job?"
    }
    private var confirmMessage: String {
        switch model.pendingConfirmation {
        case .abortAndPause?:
            "The build stops and the queue pauses. Queued jobs stay in order. The checkout is safe to edit only after xq reports it restored."
        default:
            "xq asks the running build to stop and restores the checkout before the next job."
        }
    }
}

struct ControlsToolbar: ToolbarContent {
    let model: QueueViewModel
    let recovery: QueueDiagnostic.Repair?
    let openSetup: () -> Void

    var body: some ToolbarContent {
        ToolbarItemGroup {
            if let snapshot = model.snapshot {
                if recovery == nil {
                    if model.canResume {
                        Button { Task { await model.resume() } } label: {
                            Label("Resume", systemImage: "play.fill").labelStyle(.titleAndIcon)
                        }
                            .accessibilityIdentifier("queue-resume")
                            .help("Resume dispatching queued jobs")
                    } else {
                        Button { Task { await model.pause() } } label: {
                            Label("Pause", systemImage: "pause.fill").labelStyle(.titleAndIcon)
                        }
                            .accessibilityIdentifier("queue-pause")
                            .disabled(!model.canPause)
                            .help("Pause before the next job. The active job finishes normally")
                    }
                    if model.isMainWorktree && model.canAbortAndPause {
                        Button(role: .destructive) { model.requestAbortAndPause() } label: {
                            Label("Cancel and Pause…", systemImage: "stop.circle").labelStyle(.titleAndIcon)
                        }
                        .accessibilityIdentifier("queue-cancel-and-pause")
                        .help("Cancel the active job and pause so you can edit the main worktree")
                    }
                }
                Menu {
                    if recovery != .setup { Button("Set Up Queue and Agents…", action: openSetup) }
                    if recovery == nil {
                        if !model.isMainWorktree && model.canAbortAndPause {
                            Button("Cancel and Pause…") { model.requestAbortAndPause() }
                        }
                        if model.isDedicated {
                            Button("Clean Builder…") { Task { await model.previewCleanup() } }
                        }
                    }
                    Divider()
                    Button("Copy Repository Path") { Pasteboard.copy(snapshot.worktreePath) }
                    if snapshot.status.builder.path != snapshot.worktreePath {
                        Button("Copy Builder Path") { Pasteboard.copy(snapshot.status.builder.path) }
                    }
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
    let chooseRepository: () -> Void
    let openSetup: () -> Void
    let refresh: () -> Void

    var body: some View {
        let explanation = [diagnostic.explanation, hasStale ? "Showing the last known queue. Edit safety is unverified." : nil]
            .compactMap { $0 }.joined(separator: "\n")
        Notice(.warning, title: diagnostic.title, message: explanation.isEmpty ? nil : explanation,
               details: diagnostic.details) {
            switch diagnostic.repair {
            case .chooseRepository: Button("Choose Repository…", action: chooseRepository)
            case .setup: Button("Set Up…", action: openSetup)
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
               details: details?.isEmpty == false ? details : nil, detailsID: "terminal-repair-details") {
            Button(terminal.actionTitle) { Task { await terminal.install() } }
                .disabled(terminal.isWorking)
                .accessibilityIdentifier("terminal-restore")
        }
    }
}

struct SetupPresentation: Identifiable {
    let id = UUID()
    let isFirstRun: Bool
}
