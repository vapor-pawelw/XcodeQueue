import Foundation
import Observation

public struct QueueSnapshot: Equatable, Sendable {
    public var status: QueueStatus
    public var fetchedAt: Date
    public var worktreePath: String
    var controlWorktree: SetupWorktree?
}

public enum CleanupState: Equatable, Sendable {
    case idle
    case previewing
    /// Preview shown; nothing is deleted until the user confirms.
    case preview(CleanReport)
    case applying
    case finished(CleanReport)
    case failed(String)
}

/// Pending destructive or hard-to-undo action that needs an explicit confirm.
public struct PendingConfirmation: Identifiable, Equatable, Sendable {
    public enum Action: Equatable, Sendable {
        case cancelActive, cancelQueuedWithoutGuard, abortAndPause, abortCurrentAndPause
    }

    public let id = UUID()
    public let action: Action
    public var jobID: String { admission.id }
    fileprivate let admission: JobAdmission
    fileprivate let settings: GUISettings

    fileprivate init(action: Action, job: Job, settings: GUISettings) {
        self.action = action
        admission = JobAdmission(job)
        self.settings = settings
    }
}

public enum JobOutput: Equatable, Sendable {
    case loading
    case waitingToStart
    case waitingForOutput
    case empty
    case unavailable(String)
    case captured(String, refreshIssue: String?)
}

/// Holds no queue state of its own. Every value is a projection of the last
/// `xq status --json` result, so closing and reopening the GUI during a job
/// reattaches by polling again and cannot affect the job.
@MainActor
@Observable
public final class QueueViewModel {
    public private(set) var settings: GUISettings
    public private(set) var snapshot: QueueSnapshot?
    /// Set when the latest refresh failed. The previous snapshot stays visible.
    public private(set) var connectionError: XQError?
    public private(set) var lastSuccessfulRefresh: Date?
    public private(set) var isRefreshing = false
    public private(set) var actionInFlight = false
    public private(set) var actionError: String?
    private var failedQueuedCancel: JobAdmission?
    // A failed poll invalidates buttons and confirmations. Only a change of
    // target invalidates results of commands that have already launched.
    private var cancellationSession = UUID()
    private var actionSession = UUID()
    private var refreshAfterCancel = false

    public var actionErrorTitle: String {
        guard let admission = failedQueuedCancel, connectionError == nil,
              let job = status?.jobs.first(where: admission.matches) else { return "Queue action failed" }
        let id = admission.id
        if job.isTerminal { return "\(id) has already finished." }
        if job.phase != .queued { return "\(id) started. This request didn’t stop it." }
        return "Could not cancel \(id) while queued."
    }

    public var selectedJobID: String? {
        didSet { if selectedJobID != oldValue { logText = nil; logError = nil } }
    }
    public private(set) var logText: String?
    public private(set) var logError: String?
    public private(set) var cleanup: CleanupState = .idle
    public private(set) var pendingConfirmation: PendingConfirmation?

    public var logTail = 200
    public var pollInterval: Duration = .seconds(2)

    private let runnerFactory: @Sendable () -> any CommandRunning
    private let now: @Sendable () -> Date
    private var pollTask: Task<Void, Never>?

    public init(
        settings: GUISettings,
        runner: @escaping @Sendable () -> any CommandRunning = { ProcessCommandRunner() },
        now: @escaping @Sendable () -> Date = { Date() }
    ) {
        self.settings = settings
        self.runnerFactory = runner
        self.now = now
    }

    // MARK: Derived state

    public var status: QueueStatus? { snapshot?.status }
    public var screen: QueueScreen { QueueScreen(snapshot: snapshot, error: connectionError) }
    /// The error to show as a diagnostic bar. Routine first-time setup has its own
    /// empty state and needs none, but a failure stays visible, with or without
    /// a last-known queue.
    public var diagnosticError: XQError? {
        guard let connectionError else { return nil }
        if case .needsSetup = screen { return nil }
        return connectionError
    }
    /// Only a current queue can verify that the checkout is safe to edit.
    public var editSafety: EditSafety? { connectionError == nil ? status.map(EditSafety.init) : nil }
    public var selectedJob: Job? { status?.jobs.first { $0.id == selectedJobID } }
    public var selectedJobOutput: JobOutput? {
        guard let job = selectedJob else { return nil }
        let issue = connectionError == nil ? logError : "Output is unavailable while the queue is disconnected."
        if let logText, !logText.isEmpty { return .captured(logText, refreshIssue: issue) }
        if let issue { return .unavailable(issue) }
        guard logText != nil else { return .loading }
        switch job.phase {
        case .queued: return .waitingToStart
        case .staging, .checkingAssets, .running: return job.lastOutputAt == nil ? .waitingForOutput : .empty
        default: return .empty
        }
    }
    public var isMainWorktree: Bool { status?.builder.mode == .mainWorktree }
    public var isDedicated: Bool { status?.builder.mode == .dedicated || isPool }
    public var isPool: Bool { status?.builder.mode == .pool }
    public var activeJob: Job? { status?.activeJob }

    public var queuedJobs: [Job] { status?.jobs.filter { $0.phase == .queued } ?? [] }
    public var runningJobs: [Job] {
        status?.jobs.filter { !$0.isTerminal && $0.phase != .queued } ?? []
    }
    /// Completed jobs, newest first. Their outcome, diagnostics and output stay available.
    public var historyJobs: [Job] { (status?.jobs.filter(\.isTerminal) ?? []).reversed() }

    public func canCancel(_ job: Job) -> Bool {
        guard connectionError == nil, snapshot?.controlWorktree != nil, !job.isTerminal else { return false }
        switch job.phase {
        case .queued?, .staging?, .checkingAssets?, .running?: return true
        default: return false
        }
    }

    public var canPause: Bool { status.map { !$0.paused } ?? false }
    public var canResume: Bool { status?.paused ?? false }
    public var canAbortAndPause: Bool {
        guard let job = abortTarget, job.phase != .queued else { return false }
        return canCancel(job)
    }

    private var abortTarget: Job? {
        guard let status else { return nil }
        if isPool {
            guard status.guardedAbort == true else { return nil }
            if let selectedJobID, let job = status.activeJobs.first(where: { $0.id == selectedJobID }) {
                return job
            }
        }
        return status.activeJob
    }

    /// Mirrors the CLI's cleanup preconditions so the UI explains refusals up
    /// front. The CLI remains the authority and is re-checked on apply.
    public var cleanupUnavailableReason: String? {
        guard let status else { return "Status is not loaded." }
        guard isDedicated else {
            return "Cleanup applies only to a dedicated builder."
        }
        guard status.builder.health == .healthy else {
            return isPool ? "A builder slot is blocked." : "The builder is blocked."
        }
        guard status.paused else { return "Pause the queue first." }
        guard status.activeJobs.isEmpty else {
            return isPool ? "Wait for active jobs to finish." : "Wait for the active job to finish."
        }
        if isPool && !status.readyToEdit { return "Wait for the pool checkouts to be verified." }
        return nil
    }

    public func updateSettings(_ new: GUISettings) {
        if settings.repositoryPath != new.repositoryPath || settings.cliPath != new.cliPath {
            selectedJobID = nil
        }
        invalidateActionTarget()
        settings = new
        snapshot = nil
        connectionError = nil
        cleanup = .idle
        Task { await refresh() }
    }

    private func invalidateActionTarget() {
        pendingConfirmation = nil
        cancellationSession = UUID()
        actionSession = UUID()
        clearActionError()
    }

    // MARK: Polling

    public func startPolling() {
        guard pollTask == nil else { return }
        pollTask = Task { [weak self] in
            while !Task.isCancelled {
                guard let self else { return }
                await self.refresh()
                try? await Task.sleep(for: self.pollInterval)
            }
        }
    }

    public func stopPolling() { pollTask?.cancel(); pollTask = nil }

    public func refresh() async {
        guard !isRefreshing else { return }
        let requestedSettings = settings
        isRefreshing = true
        defer {
            isRefreshing = false
            // A repository switch can finish while the old read is still in flight.
            if settings != requestedSettings || refreshAfterCancel {
                refreshAfterCancel = false
                Task { await refresh() }
            }
        }
        do {
            let client = try requestedSettings.makeClient(runner: runnerFactory())
            let (status, worktree) = try await client.queueWithWorktree()
            guard requestedSettings == settings else { return }
            if let snapshot, snapshot.controlWorktree != worktree {
                let interrupted = pendingConfirmation != nil || actionInFlight
                invalidateActionTarget()
                if interrupted { actionError = XQError.worktreeChanged.errorDescription }
            }
            snapshot = QueueSnapshot(status: status, fetchedAt: now(),
                                     worktreePath: worktree?.scope.root ?? requestedSettings.repositoryPath,
                                     controlWorktree: worktree)
            lastSuccessfulRefresh = now()
            connectionError = nil
            if let pendingConfirmation, !canConfirm(pendingConfirmation, status: status) {
                expireConfirmation(pendingConfirmation, status: status)
            }
            if selectedJob == nil { selectedJobID = status.activeJobs.first?.id }
            await refreshLogs(client: client)
        } catch {
            if requestedSettings == settings {
                connectionError = (error as? XQError) ?? .launchFailed(error.localizedDescription)
                cancellationSession = UUID()
                dismissConfirmation()
            }
        }
    }

    private func refreshLogs(client: XQClient) async {
        guard let job = selectedJob else { return }
        let requestedSettings = settings
        do {
            let text = try await client.logs(job.reference, tail: logTail)
            if selectedJobID == job.id, settings == requestedSettings { logText = text; logError = nil }
        } catch {
            guard selectedJobID == job.id, settings == requestedSettings else { return }
            if (error as? XQError)?.isMissingJobLog == true, job.lastOutputAt == nil, (logText ?? "").isEmpty {
                logText = ""
                logError = nil
            } else {
                logError = error.localizedDescription
            }
        }
    }

    // MARK: Controls

    /// Capture the connection when the control is drawn. A delayed button or
    /// context menu may survive a switch to another queue with the same job IDs.
    public func cancelAction(for job: Job) -> @MainActor () async -> Void {
        { [cancellationSession] in await self.cancel(job, session: cancellationSession) }
    }

    private func cancel(_ displayed: Job, session: UUID) async {
        let admission = JobAdmission(displayed)
        guard session == cancellationSession, pendingConfirmation == nil, !actionInFlight,
              canCancel(displayed), let status, let worktree = snapshot?.controlWorktree,
              let job = status.jobs.first(where: admission.matches), canCancel(job) else { return }
        let active = status.activeJobs.contains { $0.id == job.id }
        if job.phase != .queued {
            guard active else { return }
            pendingConfirmation = PendingConfirmation(action: .cancelActive, job: job, settings: settings)
            return
        }
        // Never turn a click on an active row into a one-click cancellation after requeue.
        guard displayed.phase == .queued, !active else { return }
        if status.guardedCancel == true {
            await perform(queuedCancel: admission) { client in
                try await self.cancelWhileQueued(admission, in: worktree, session: session, client: client)
            }
        } else {
            pendingConfirmation = PendingConfirmation(action: .cancelQueuedWithoutGuard, job: job, settings: settings)
        }
    }

    private func cancelWhileQueued(_ admission: JobAdmission, in worktree: SetupWorktree,
                                   session: UUID, client: XQClient) async throws {
        guard session == cancellationSession else { return }
        // Some CLIs can guard the phase but cannot bind a numbered reference
        // to an admission. Revalidate it before sending their guarded command.
        if admission.token == nil {
            let latest = try await client.forControl(in: worktree).queueStatus()
            guard session == cancellationSession else { return }
            guard latest.guardedCancel == true, let job = latest.jobs.first(where: admission.matches) else {
                actionError = "The job or available queue controls changed. Review the refreshed queue before trying again."
                return
            }
            guard job.phase == .queued, !job.isTerminal, !latest.activeJobs.contains(where: admission.matches) else {
                failedQueuedCancel = admission
                actionError = "\(admission.id) is no longer queued. No cancellation was sent."
                return
            }
        }
        try await client.forControl(in: worktree).cancelIfQueued(admission.id, ifJob: admission.token)
    }

    public func pause() async { await perform { try await $0.pause() } }
    public func resume() async { await perform { try await $0.resume() } }

    public func requestAbortAndPause() {
        guard let job = abortTarget, let status, canAbortAndPause,
              pendingConfirmation == nil, !actionInFlight else { return }
        let action: PendingConfirmation.Action = status.guardedAbort == true ? .abortAndPause : .abortCurrentAndPause
        pendingConfirmation = PendingConfirmation(action: action, job: job, settings: settings)
    }

    public func confirm(_ confirmation: PendingConfirmation) async {
        guard pendingConfirmation == confirmation, !actionInFlight, canConfirm(confirmation, status: status) else { return }
        let queuedCancel = confirmation.action == .cancelQueuedWithoutGuard ? confirmation.admission : nil
        await perform(queuedCancel: queuedCancel) { try await self.confirm(confirmation, client: $0) }
    }

    private func confirm(_ confirmation: PendingConfirmation, client: XQClient) async throws {
        guard pendingConfirmation == confirmation, let worktree = snapshot?.controlWorktree else { return }
        let latest: QueueStatus
        do {
            latest = try await client.forControl(in: worktree).queueStatus()
        } catch {
            guard pendingConfirmation == confirmation else { return }
            dismissConfirmation()
            throw error
        }
        guard pendingConfirmation == confirmation else { return }
        guard canConfirm(confirmation, status: latest) else {
            expireConfirmation(confirmation, status: latest)
            return
        }
        dismissConfirmation()
        // The link or .git marker could have changed during the preflight.
        let client = try client.forControl(in: worktree)
        switch confirmation.action {
        case .cancelActive, .cancelQueuedWithoutGuard:
            try await client.cancel(confirmation.jobID, ifJob: confirmation.admission.token)
        case .abortAndPause:
            try await client.pauseIfActive(confirmation.jobID, ifJob: confirmation.admission.token)
        case .abortCurrentAndPause: try await client.pause(abort: true)
        }
    }

    private func canConfirm(_ confirmation: PendingConfirmation, status: QueueStatus?) -> Bool {
        guard confirmation.settings == settings, let status,
              let job = status.jobs.first(where: confirmation.admission.matches), canCancel(job) else { return false }
        let listedActive = status.activeJobs.contains { $0.id == job.id }
        let active = listedActive && job.phase != .queued
        switch confirmation.action {
        case .cancelActive: return active
        case .cancelQueuedWithoutGuard: return !listedActive && job.phase == .queued && status.guardedCancel != true
        case .abortAndPause: return active && status.guardedAbort == true
        case .abortCurrentAndPause: return active && status.guardedAbort != true
        }
    }

    private func expireConfirmation(_ confirmation: PendingConfirmation, status: QueueStatus) {
        dismissConfirmation()
        if confirmation.action == .cancelQueuedWithoutGuard,
           status.activeJobs.contains(where: confirmation.admission.matches) {
            failedQueuedCancel = confirmation.admission
            actionError = "The job started before confirmation. Choose Cancel Job again to confirm stopping the active build."
        }
    }

    public func dismissConfirmation() { pendingConfirmation = nil }

    private func perform(queuedCancel: JobAdmission? = nil, _ action: @Sendable (XQClient) async throws -> Void) async {
        guard !actionInFlight else { return }
        let session = actionSession
        actionInFlight = true
        clearActionError()
        defer { actionInFlight = false }
        do {
            try await action(try settings.makeClient(runner: runnerFactory()))
        } catch {
            guard session == actionSession else { return }
            actionError = (error as? XQError)?.errorDescription ?? error.localizedDescription
            if case XQError.commandFailed = error { failedQueuedCancel = queuedCancel }
        }
        guard session == actionSession else { return }
        // A poll that started before the guarded command can still show it waiting.
        if queuedCancel != nil && isRefreshing { refreshAfterCancel = true }
        await refresh()
    }

    public func clearActionError() { actionError = nil; failedQueuedCancel = nil }

    // MARK: Cleanup

    public func previewCleanup() async {
        if let reason = cleanupUnavailableReason { cleanup = .failed(reason); return }
        cleanup = .previewing
        do {
            let client = try settings.makeClient(runner: runnerFactory())
            cleanup = .preview(try await client.cleanPreview())
        } catch {
            cleanup = .failed((error as? XQError)?.errorDescription ?? error.localizedDescription)
        }
    }

    /// Only valid from a displayed preview, which is the confirmation step.
    public func confirmCleanup() async {
        guard case .preview = cleanup else { return }
        if let reason = cleanupUnavailableReason { cleanup = .failed(reason); return }
        cleanup = .applying
        do {
            let client = try settings.makeClient(runner: runnerFactory())
            cleanup = .finished(try await client.cleanApply())
        } catch {
            cleanup = .failed((error as? XQError)?.errorDescription ?? error.localizedDescription)
        }
        await refresh()
    }

    public func dismissCleanup() { cleanup = .idle }
}
