import SwiftUI
import XQCore

struct ContentView: View {
    @Bindable var model: QueueViewModel
    let terminal: TerminalCommandModel
    @State private var showingSettings = false
    @State private var setupPresentation: SetupPresentation?

    var body: some View {
        VStack(spacing: 0) {
            // Banners sit directly under the toolbar and content takes the rest.
            if terminal.needsRestore { TerminalBanner(terminal: terminal) }
            if let error = model.diagnosticError {
                DiagnosticBanner(
                    error: error, hasStale: model.snapshot != nil,
                    openSettings: { showingSettings = true },
                    openSetup: error.isUnregisteredRepository || error == .notConfigured
                        ? { setupPresentation = SetupPresentation(isFirstRun: false) } : nil)
            }
            switch model.screen {
            case .queue:
                if let status = model.status, let safety = model.editSafety {
                    BuilderHeader(status: status, safety: safety)
                        .accessibilityIdentifier(model.settings.cliSource == .bundled && model.connectionError == nil
                                                 ? "queue-using-bundled-xq" : "queue-builder-status")
                    Divider()
                    NavigationSplitView {
                        JobSidebar(model: model)
                            .navigationSplitViewColumnWidth(min: 280, ideal: 320)
                    } detail: {
                        if let job = model.selectedJob {
                            JobDetail(model: model, job: job)
                        } else {
                            ContentUnavailableView("Select a job", systemImage: "list.bullet.rectangle",
                                                   description: Text("Choose a job to see its commit, timing and captured output."))
                        }
                    }
                }
            case .reading:
                ProgressView("Reading queue…").frame(maxWidth: .infinity, maxHeight: .infinity)
            case .needsSetup(let reason):
                SetupEmptyState(reason: reason, repository: model.settings.repositoryPath) {
                    setupPresentation = SetupPresentation(isFirstRun: false)
                }
            case .unavailable:
                // The diagnostic above has the details and the actions.
                ContentUnavailableView(
                    "Queue unavailable", systemImage: "exclamationmark.triangle",
                    description: Text("Fix the problem above, then refresh."))
                    .frame(maxWidth: .infinity, maxHeight: .infinity)
            }
            if let message = model.actionError {
                ActionErrorBar(message: message) { model.clearActionError() }
            }
        }
        .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .top)
        .toolbar {
            ControlsToolbar(model: model, showingSettings: $showingSettings) {
                setupPresentation = SetupPresentation(isFirstRun: false)
            }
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
                applied.save()
                model.updateSettings(applied)
                terminal.refresh()
            } finish: { chosen in
                OnboardingPreference.markDismissed()
                if let chosen {
                    chosen.save()
                    model.updateSettings(chosen)
                }
                terminal.refresh()
                setupPresentation = nil
            }
        }
        .sheet(isPresented: $showingSettings) { SettingsView(model: model, terminal: terminal) }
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
    @Bindable var model: QueueViewModel
    @Binding var showingSettings: Bool
    let openSetup: () -> Void

    var body: some ToolbarContent {
        ToolbarItemGroup {
            if model.canResume {
                Button { Task { await model.resume() } } label: { Label("Resume", systemImage: "play.fill") }
                    .help("Resume dispatching queued jobs")
            } else {
                Button { Task { await model.pause() } } label: { Label("Pause", systemImage: "pause.fill") }
                    .disabled(!model.canPause)
                    .help("Pause before the next job. The active job finishes normally")
            }
            if model.isMainWorktree {
                Button(role: .destructive) { model.requestAbortAndPause() } label: {
                    Label("Abort and Pause", systemImage: "stop.circle")
                }
                .disabled(!model.canAbortAndPause)
                .help("Cancel the active job and pause so you can edit the main worktree")
            }
            Menu {
                if !model.isMainWorktree {
                    Button("Cancel Active Job and Pause…") { model.requestAbortAndPause() }
                        .disabled(!model.canAbortAndPause)
                }
                Button("Set Up Queue and Agents…", action: openSetup)
                Button("Clean Builder…") { Task { await model.previewCleanup() } }
                    .disabled(model.isMainWorktree || model.status == nil)
            } label: { Label("More", systemImage: "ellipsis.circle") }
            .accessibilityIdentifier("more-menu")
            Button { Task { await model.refresh() } } label: { Label("Refresh", systemImage: "arrow.clockwise") }
                .disabled(model.isRefreshing)
            Button { showingSettings = true } label: { Label("Settings", systemImage: "gearshape") }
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
    let error: XQError
    let hasStale: Bool
    let openSettings: () -> Void
    var openSetup: (() -> Void)?

    var body: some View {
        HStack(alignment: .top, spacing: 10) {
            Image(systemName: "exclamationmark.triangle.fill").foregroundStyle(.orange)
            VStack(alignment: .leading, spacing: 2) {
                Text(error.errorDescription ?? "Unknown error").textSelection(.enabled)
                if hasStale {
                    Text("Showing the last known state. Jobs are unaffected by this window.")
                        .font(.caption).foregroundStyle(.secondary)
                }
            }
            Spacer()
            if let openSetup { Button("Set Up…", action: openSetup) }
            Button("Settings…", action: openSettings)
        }
        .padding(10)
        .background(.orange.opacity(0.15))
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
                Text("This app keeps working with its own xq.").font(.caption).foregroundStyle(.secondary)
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
