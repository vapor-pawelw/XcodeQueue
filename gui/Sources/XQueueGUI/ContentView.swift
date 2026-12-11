import SwiftUI
import XQCore

struct ContentView: View {
    @Bindable var model: QueueViewModel
    let terminal: TerminalCommandModel
    @State private var setupPresentation: SetupPresentation?

    var body: some View {
        let diagnostic = model.diagnosticError.map(QueueDiagnostic.init(error:))
        VStack(spacing: 0) {
            // Banners sit directly under the toolbar and content takes the rest.
            if terminal.needsRestore { TerminalBanner(terminal: terminal) }
            if let diagnostic {
                DiagnosticBanner(
                    diagnostic: diagnostic, hasStale: model.snapshot != nil,
                    isRefreshing: model.isRefreshing, chooseRepository: chooseRepository,
                    openSetup: openSetup, refresh: { Task { await model.refresh() } })
            }
            switch model.screen {
            case .queue:
                if let snapshot = model.snapshot {
                    BuilderHeader(repository: snapshot.worktreePath, builder: snapshot.status.builder,
                                  safety: model.editSafety, paused: snapshot.status.paused)
                        .accessibilityIdentifier(model.settings.cliSource == .bundled && model.connectionError == nil
                                                 ? "queue-using-bundled-xq" : "queue-builder-status")
                    Divider()
                    if snapshot.status.jobs.isEmpty {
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
                        NavigationSplitView {
                            JobSidebar(model: model)
                                .navigationSplitViewColumnWidth(min: 280, ideal: 320)
                        } detail: {
                            if let job = model.selectedJob, let output = model.selectedJobOutput {
                                JobDetail(model: model, job: job, output: output).id(job.id)
                            } else {
                                ContentUnavailableView("Select a job", systemImage: "list.bullet.rectangle")
                            }
                        }
                    }
                }
            case .reading:
                ProgressView("Reading queue…").frame(maxWidth: .infinity, maxHeight: .infinity)
            case .needsSetup(let reason):
                SetupEmptyState(reason: reason, repository: model.settings.repositoryPath, openSetup: openSetup)
            case .unavailable:
                Spacer(minLength: 0)
            }
            if let message = model.actionError {
                ActionErrorBar(message: message) { model.clearActionError() }
            }
        }
        .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .top)
        .toolbar {
            ControlsToolbar(model: model, recovery: diagnostic?.repair, openSetup: openSetup)
        }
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
                if recovery != .retry {
                    Button { Task { await model.refresh() } } label: { Label("Refresh", systemImage: "arrow.clockwise") }
                        .disabled(model.isRefreshing)
                }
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
    @State private var showsDetails = false

    var body: some View {
        HStack(spacing: 12) {
            Image(systemName: "exclamationmark.triangle.fill")
                .foregroundStyle(.orange).accessibilityHidden(true)
            VStack(alignment: .leading, spacing: 3) {
                Text(diagnostic.title).font(.callout.weight(.semibold))
                if let explanation = diagnostic.explanation {
                    Text(explanation).font(.caption).foregroundStyle(.secondary)
                }
                if hasStale {
                    Text("Showing the last known queue. Edit safety is unverified.")
                        .font(.caption).foregroundStyle(.secondary)
                }
            }
            Spacer()
            Button("Details…") { showsDetails.toggle() }
                .accessibilityIdentifier("diagnostic-details")
                .popover(isPresented: $showsDetails) {
                    VStack(alignment: .leading, spacing: 10) {
                        Text("Diagnostic details").font(.headline)
                        ScrollView {
                            Text(diagnostic.details).font(.caption.monospaced())
                                .textSelection(.enabled)
                                .frame(maxWidth: .infinity, alignment: .leading)
                        }
                        .frame(maxHeight: 140)
                        Button("Copy Details") { Pasteboard.copy(diagnostic.details) }
                            .accessibilityIdentifier("copy-diagnostic-details")
                    }
                    .frame(width: 440)
                    .padding()
                }
            switch diagnostic.repair {
            case .chooseRepository: Button("Choose Repository…", action: chooseRepository)
            case .setup: Button("Set Up…", action: openSetup)
            case .settings: SettingsLink { Text("Open Settings") }
            case .retry: Button("Retry", action: refresh).disabled(isRefreshing)
            }
        }
        .padding(.horizontal, 16)
        .padding(.vertical, 10)
        .background(.orange.opacity(0.10))
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("queue-diagnostic")
    }
}

/// Shown only when XcodeQueue set the Terminal command up earlier and it has
/// since been deleted, gone stale or lost its PATH entry. The app is unaffected.
struct TerminalBanner: View {
    let terminal: TerminalCommandModel

    var body: some View {
        HStack(alignment: .top, spacing: 10) {
            Image(systemName: "terminal").foregroundStyle(.orange)
            VStack(alignment: .leading, spacing: 2) {
                Text(terminal.summary)
                if let outcome = terminal.lastOutcome, !outcome.isSuccess {
                    Text((outcome.errors + [outcome.conflict].compactMap { $0 }).joined(separator: " "))
                        .font(.caption).foregroundStyle(.red).textSelection(.enabled)
                }
            }
            Spacer()
            Button(terminal.actionTitle) { Task { await terminal.install() } }
                .disabled(terminal.isWorking)
                .accessibilityIdentifier("terminal-restore")
        }
        .padding(10)
        .background(.orange.opacity(0.15))
    }
}

struct ActionErrorBar: View {
    let message: String
    let dismiss: () -> Void
    var body: some View {
        HStack {
            Image(systemName: "xmark.octagon.fill").foregroundStyle(.red)
            Text(message).textSelection(.enabled)
            Spacer()
            Button("Dismiss", action: dismiss)
        }
        .padding(10).background(.red.opacity(0.12))
    }
}

struct SetupPresentation: Identifiable {
    let id = UUID()
    let isFirstRun: Bool
}
