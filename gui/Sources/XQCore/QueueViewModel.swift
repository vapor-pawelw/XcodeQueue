import Foundation
import Observation

public struct QueueSnapshot: Equatable, Sendable {
    public var status: QueueStatus
    public var fetchedAt: Date
    public var worktreePath: String
    var controlWorktree: SetupWorktree?
    var dispatchWorktree: DispatchWorktree?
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
    public var isRefreshing: Bool { refreshTask != nil }
    public var actionInFlight: Bool { mutation != nil }
    // A final status read still blocks repeat actions in this window. It can
    // be discarded when switching repositories once the command has exited.
    var executingCommand: Bool { mutation?.readingResult == false }
    public private(set) var actionError: String?
    private var failedQueuedCancel: JobAdmission?
    // A failed poll invalidates buttons and confirmations. Only a change of
    // target invalidates results of commands that have already launched.
    private var cancellationSession = UUID()
    private var actionSession = UUID()

    public var actionErrorTitle: String {
        guard let admission = failedQueuedCancel, connectionError == nil,
              let job = status?.jobs.first(where: admission.matches) else { return "Queue action failed" }
        let id = admission.id
        if job.isTerminal { return "\(id) has already finished." }
        if job.phase != .queued { return "\(id) started. This request didn’t stop it." }
        return "Could not cancel \(id) while queued."
    }

    public var selectedJobID: String? {
        didSet {
            if selectedJobID != oldValue { resetSelectionOutput() }
        }
    }
    public private(set) var logText: String?
    public private(set) var logError: String?
    public private(set) var cleanup: CleanupState = .idle
    // Settings equality alone cannot detect a switch away and back.
    public private(set) var cleanupSessionID = UUID()
    public private(set) var pendingConfirmation: PendingConfirmation?

    public var logTail = LogDepth.standard.rawValue {
        didSet { if logTail != oldValue { resetLogs() } }
    }
    public var pollInterval: Duration = .seconds(2)

    private let runnerFactory: @Sendable () -> any CommandRunning
    private let now: @Sendable () -> Date
    private var pollTask: Task<Void, Never>?
    private var refreshTask: Task<Void, Never>?
    private var mutation: (generation: Int, task: Task<Void, Never>, readingResult: Bool)?
    private var needsFreshStatus = false
    @ObservationIgnored private var settingsGeneration = 0
    private var historyWindow = XQClient.History.full
    @ObservationIgnored private var refreshGeneration = 0
    // The refresh may follow a selection change. Only the individual read
    // needs cancelling when the selected job or tail changes.
    @ObservationIgnored private var logRefreshTask: Task<Void, Never>?
    @ObservationIgnored private var logRead: Task<String, Error>?
    @ObservationIgnored private var logReadInterrupted = false
    @ObservationIgnored private var finalLog: FinalLog?

    // Keep only the identity of the selected job's last successful final
    // read. A job can carry thousands of diagnostics in an older queue.
    private struct FinalLog: Equatable {
        let id: String
        let outcome: JobOutcome
        let admittedAt: Date
        let finishedAt: Date?
        let lastOutputAt: Date?

        init?(_ job: Job) {
            guard let outcome = job.outcome else { return nil }
            id = job.id
            self.outcome = outcome
            admittedAt = job.admittedAt
            finishedAt = job.finishedAt
            lastOutputAt = job.lastOutputAt
        }
    }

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
    /// Keep Command-R available even if a limited request failed before
    /// the first snapshot and the suggested repair is to change Settings.
    public var canRetryFullHistory: Bool { historyWindow != .full }
    /// The error to show as a diagnostic bar. Routine first-time setup has its own
    /// empty state and needs none, but a failure stays visible, with or without
    /// a last-known queue.
    public var diagnosticError: XQError? {
        guard let connectionError else { return nil }
        if case .needsSetup = screen { return nil }
        return connectionError
    }
    /// Only a current queue can verify that the checkout is safe to edit.
    public var editSafety: EditSafety? {
        guard connectionError == nil, !needsFreshStatus else { return nil }
        // A newly selected folder may be another worktree of the same queue.
        // Its interim snapshot can populate the UI but cannot grant clearance.
        if let mutation, mutation.generation != settingsGeneration { return nil }
        return status.map(EditSafety.init)
    }
    public var selectedJob: Job? {
        guard let selectedJobID else { return nil }
        return status?.jobs.first { $0.id == selectedJobID }
    }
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

    /// A manual selection can arrive just after the two-second status poll.
    /// Join any read following that selection before requesting the new tail.
    public func loadOutputIfNeeded(for jobID: String) async {
        let generation = refreshGeneration
        guard jobID == selectedJobID, selectedJobOutput == .loading else { return }
        await logRefreshTask?.value
        guard !Task.isCancelled, generation == refreshGeneration, !needsFreshStatus,
              jobID == selectedJobID, selectedJobOutput == .loading,
              let client = try? settings.makeClient(runner: runnerFactory()) else { return }
        beginLogRefresh(client: client, attempts: 1)
        await logRefreshTask?.value
    }

    /// A menu opened on another job must not expand the current selection.
    public func requestLogDepth(_ depth: LogDepth, for jobID: String) async {
        guard selectedJob?.id == jobID, connectionError == nil, !isRefreshing,
              logTail != depth.rawValue else { return }
        logTail = depth.rawValue
        await reloadSelectedOutput()
    }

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

    private var dispatchWorktree: DispatchWorktree? { connectionError == nil ? snapshot?.dispatchWorktree : nil }
    public var canPause: Bool { !actionInFlight && dispatchWorktree != nil && status?.paused == false }
    public var canResume: Bool { !actionInFlight && dispatchWorktree != nil && status?.paused == true }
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
        guard connectionError == nil else { return "Reconnect to the queue before cleaning." }
        guard let status else { return "Status is not loaded." }
        guard !actionInFlight, editSafety != nil else { return "Wait for a current queue status before cleaning." }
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
        guard editSafety?.isSafeToEdit == true else {
            return isPool ? "Wait for the pool checkouts to be verified." : "Wait for the builder checkout to be verified."
        }
        return nil
    }

    public func updateSettings(_ new: GUISettings) {
        // A -> B -> A must invalidate both of the previous reads. Don't make
        // the new repository wait for a slow or unreachable old one.
        settingsGeneration += 1
        // A post-command status lookup can outlive its worktree. Only an
        // actual command still in progress must gate the newly opened queue.
        if mutation?.readingResult == true { mutation = nil }
        invalidateRefresh()
        logRefreshTask?.cancel()
        logRefreshTask = nil
        logRead = nil
        historyWindow = .full
        let changedTarget = settings.repositoryPath != new.repositoryPath || settings.cliPath != new.cliPath
        if changedTarget, selectedJobID != nil {
            selectedJobID = nil
        } else {
            resetLogs()
        }
        invalidateActionTarget()
        settings = new
        snapshot = nil
        lastSuccessfulRefresh = nil
        connectionError = nil
        _ = beginRefresh()
    }

    private func invalidateActionTarget() {
        pendingConfirmation = nil
        cancellationSession = UUID()
        actionSession = UUID()
        dismissCleanup()
        clearActionError()
    }

    // MARK: Polling

    public func startPolling() {
        guard pollTask == nil else { return }
        pollTask = Task { [weak self] in
            while !Task.isCancelled {
                // A slow or repeatedly superseded log must never delay status.
                await self?.beginRefresh().value
                guard let interval = self?.pollInterval else { return }
                try? await Task.sleep(for: interval)
            }
        }
    }

    public func stopPolling() { pollTask?.cancel(); pollTask = nil }

    /// Gather a point-in-time report on demand, independently of polling.
    public func diagnosticReport(terminal: TerminalCommandStatus? = nil) async throws -> String {
        let generation = settingsGeneration
        let report = DiagnosticReport(model: self, terminal: terminal, now: now())
        let text = try await report.collect(settings: settings, snapshot: snapshot, runner: runnerFactory())
        try Task.checkCancellation()
        guard generation == settingsGeneration else { throw XQError.worktreeChanged }
        return text
    }

    /// Explicit refresh (including Command-R) retries full history and even a
    /// completed log. Let an in-flight limited poll finish before retrying.
    public func refresh() async {
        if historyWindow != .full, let refreshTask {
            let generation = settingsGeneration
            await refreshTask.value
            guard generation == settingsGeneration else { return }
        }
        historyWindow = .full
        await reloadSelectedOutput()
    }

    private func reloadSelectedOutput() async {
        let generation = refreshGeneration
        await poll(reloadFinalLog: true)
        // Both attempts may have been cancelled by a selection change or
        // a running job finishing. Cached text may still be pre-completion.
        guard generation == refreshGeneration, connectionError == nil,
              logReadInterrupted || selectedJobOutput == .loading,
              let client = try? settings.makeClient(runner: runnerFactory()) else { return }
        beginLogRefresh(client: client, attempts: 1)
        await logRefreshTask?.value
    }

    func poll(reloadFinalLog: Bool = false) async {
        if reloadFinalLog { finalLog = nil }
        let generation = refreshGeneration
        await beginRefresh().value
        // Explicit callers also wait for the selected output. Automatic
        // polling and queue commands need only the authoritative status.
        guard generation == refreshGeneration, connectionError == nil else { return }
        await logRefreshTask?.value
    }

    private func invalidateRefresh() {
        // Keep the last snapshot for context but withdraw edit clearance
        // immediately, before dispatching a command or changing repositories.
        needsFreshStatus = true
        refreshGeneration += 1
        refreshTask?.cancel()
        refreshTask = nil
        logRead?.cancel()
        // The polling loop may still be awaiting an obsolete filesystem
        // lookup that cannot observe cancellation. Rejoin the new refresh.
        if pollTask != nil {
            stopPolling()
            startPolling()
        }
    }

    private func beginRefresh() -> Task<Void, Never> {
        if let refreshTask { return refreshTask }
        let generation = refreshGeneration
        // Coalesce callers in the original settings generation behind the
        // command. A new selection can start loading immediately.
        let command = mutation?.generation == settingsGeneration ? mutation?.task : nil
        let task = Task {
            await command?.value
            guard generation == refreshGeneration else { return }
            await loadQueue(generation: generation)
            if generation == refreshGeneration { refreshTask = nil }
        }
        refreshTask = task
        return task
    }

    private func loadQueue(generation: Int) async {
        // Never share mutable request state across a settings change.
        var history = historyWindow
        do {
            let client = try settings.makeClient(runner: runnerFactory())
            let (status, worktree, dispatch) = try await client.queueWithWorktree(history: &history)
            guard generation == refreshGeneration else { return }
            historyWindow = history
            let fetchedAt = now()
            if let snapshot, snapshot.controlWorktree != worktree || snapshot.dispatchWorktree != dispatch
                || snapshot.status.queueToken != status.queueToken {
                let interrupted = pendingConfirmation != nil || actionInFlight
                invalidateActionTarget()
                resetLogs()
                if interrupted { actionError = XQError.worktreeChanged.errorDescription }
            }
            let previous = selectedJob
            snapshot = QueueSnapshot(status: status, fetchedAt: fetchedAt,
                                     worktreePath: dispatch?.root.path ?? worktree?.scope.root ?? settings.repositoryPath,
                                     controlWorktree: worktree, dispatchWorktree: dispatch)
            lastSuccessfulRefresh = fetchedAt
            connectionError = nil
            needsFreshStatus = false
            if let pendingConfirmation, !canConfirm(pendingConfirmation, status: status) {
                expireConfirmation(pendingConfirmation, status: status)
            }
            updateSelection(previous: previous, client: client)
        } catch {
            guard generation == refreshGeneration else { return }
            logRead?.cancel()
            historyWindow = history
            connectionError = (error as? XQError) ?? .launchFailed(error.localizedDescription)
            cancellationSession = UUID()
            dismissConfirmation()
        }
    }

    private func updateSelection(previous: Job?, client: XQClient) {
        if let job = selectedJob {
            if previous?.admittedAt != job.admittedAt {
                // A reused ID belongs to a different job, even if its first
                // log read fails. Never carry the previous output across.
                resetSelectionOutput()
            } else if previous.flatMap(FinalLog.init) != FinalLog(job) {
                // A read started while running cannot supply final output.
                logRead?.cancel()
            }
        } else {
            selectedJobID = status?.activeJobs.first?.id
        }
        beginLogRefresh(client: client, attempts: 2)
    }

    private func beginLogRefresh(client: XQClient, attempts: Int) {
        guard logRefreshTask == nil, selectedJobID != nil else { return }
        logRefreshTask = Task {
            await refreshLogs(client: client, attempts: attempts)
            if !Task.isCancelled { logRefreshTask = nil }
        }
    }

    private func resetSelectionOutput() {
        if logTail == LogDepth.standard.rawValue { resetLogs() }
        else { logTail = LogDepth.standard.rawValue }
    }

    private func resetLogs() {
        logRead?.cancel()
        logReadInterrupted = false
        finalLog = nil
        logText = nil
        logError = nil
    }

    private func refreshLogs(client: XQClient, attempts: Int) async {
        // Serialize reads for this repository. Follow one selection change
        // immediately, then let the next poll pick up further changes.
        for _ in 0..<attempts {
            guard !Task.isCancelled, !needsFreshStatus, connectionError == nil, let job = selectedJob else { return }
            let key = FinalLog(job)
            if let key, key == finalLog { return }
            finalLog = nil
            let read = Task { [id = job.reference, tail = logTail] in
                try Task.checkCancellation()
                return try await client.logs(id, tail: tail)
            }
            logRead = read
            let result = await read.result
            guard !Task.isCancelled else { return }
            logRead = nil
            logReadInterrupted = read.isCancelled
            guard !logReadInterrupted else { continue }
            switch result {
            case .success(let text):
                logText = text
                logError = nil
                finalLog = key
            case .failure(let error):
                if (error as? XQError)?.isMissingJobLog == true, job.lastOutputAt == nil, (logText ?? "").isEmpty {
                    logText = ""
                    logError = nil
                } else {
                    logError = error.localizedDescription
                }
            }
            return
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
            var history = historyWindow
            let latest = try await client.forControl(in: worktree).queueStatus(history: &history)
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

    /// Settings can change away and back. Within one generation, a poll
    /// can also discover another checkout or lose the connection.
    struct DispatchTarget: Equatable {
        let generation: Int
        let session: UUID
        let worktree: DispatchWorktree?
        let queueToken: String?
    }

    var dispatchTarget: DispatchTarget {
        DispatchTarget(generation: settingsGeneration, session: cancellationSession,
                       worktree: dispatchWorktree, queueToken: status?.queueToken)
    }

    public func pause() async { await setPaused(true, for: dispatchTarget) }
    public func resume() async { await setPaused(false, for: dispatchTarget) }

    func setPaused(_ paused: Bool, for target: DispatchTarget) async {
        guard canSwitchRepository, !actionInFlight, connectionError == nil else { return }
        guard target == dispatchTarget else {
            clearActionError()
            actionError = target.generation == settingsGeneration && target.worktree != dispatchWorktree
                ? XQError.worktreeChanged.errorDescription
                : "The queue selection or connection changed. Review the current queue and try again."
            return
        }
        guard let worktree = target.worktree else {
            clearActionError()
            actionError = "Couldn’t verify the Git worktree. Check the repository in Settings and refresh the queue."
            return
        }
        guard let status, status.paused != paused else { return }
        await perform { client in
            let client = try await client.forDispatch(in: worktree)
            guard await self.dispatchTarget == target else { return }
            if let token = target.queueToken {
                // Refusal must not fall through to an unguarded retry.
                _ = try await client.execute(.setPaused(paused, ifQueue: token))
            } else if paused {
                try await client.pause()
            } else {
                try await client.resume()
            }
        }
    }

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
            var history = historyWindow
            latest = try await client.forControl(in: worktree).queueStatus(history: &history)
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

    private func perform(queuedCancel: JobAdmission? = nil,
                         _ action: @escaping @Sendable (XQClient) async throws -> Void) async {
        guard !actionInFlight else { return }
        let session = actionSession
        let generation = settingsGeneration
        invalidateRefresh()
        clearActionError()
        // The command has its own lifetime. Invalidating a read must never
        // cancel an already-dispatched mutation or retarget it to new settings.
        let task = Task {
            guard session == actionSession else { return }
            do {
                try await action(try settings.makeClient(runner: runnerFactory()))
            } catch {
                guard session == actionSession else { return }
                actionError = (error as? XQError)?.errorDescription ?? error.localizedDescription
                if case XQError.commandFailed = error { failedQueuedCancel = queuedCancel }
            }
        }
        mutation = (generation, task, false)
        let reserved = beginRefresh()
        await task.value
        mutation?.readingResult = true
        if generation == settingsGeneration {
            await reserved.value
        } else {
            // Paths cannot establish queue identity. Discard any read begun
            // during the command and recheck only the current settings.
            invalidateRefresh()
            await beginRefresh().value
        }
        // A settings change may have replaced this final read with a new
        // queue and an independent command. Leave that command in charge.
        if mutation?.task == task { mutation = nil }
    }

    public func clearActionError() { actionError = nil; failedQueuedCancel = nil }

    // MARK: Cleanup

    public var cleanupApplyUnavailableReason: String? {
        guard case .preview(let report) = cleanup else { return "Preview cleanup first." }
        guard let token = report.previewToken, CleanReport.usableToken(token) else {
            return "This preview is read-only. Update xq or choose the bundled xq in Settings under Advanced, then open a new preview."
        }
        guard report.schemaVersion == 1, report.applied == false, report.failures.isEmpty else {
            return "The preview is incomplete. Check the reported paths and preview again."
        }
        guard !report.entries.isEmpty else {
            return "No registered outputs to clean. Directories created by older xq versions stay unregistered unless explicitly added to the cleanup inventory."
        }
        return cleanupUnavailableReason
    }

    public func previewCleanup() async {
        guard cleanup != .applying else { return }
        let session = UUID()
        cleanupSessionID = session
        if let reason = cleanupUnavailableReason { cleanup = .failed(reason); return }
        cleanup = .previewing
        do {
            let client = try settings.makeClient(runner: runnerFactory())
            let report = try await client.cleanPreview()
            guard cleanupSessionID == session else { return }
            cleanup = .preview(report)
        } catch {
            guard cleanupSessionID == session else { return }
            cleanup = .failed((error as? XQError)?.errorDescription ?? error.localizedDescription)
        }
    }

    /// Only valid from a displayed preview, which is the confirmation step.
    public func confirmCleanup(_ session: UUID) async {
        guard cleanupSessionID == session, case .preview(let preview) = cleanup,
              cleanupApplyUnavailableReason == nil, let token = preview.previewToken else { return }
        cleanup = .applying
        do {
            let client = try settings.makeClient(runner: runnerFactory())
            let report = try await client.cleanApply(ifPreview: token)
            guard cleanupSessionID == session else { return }
            if report.failures.isEmpty && (report.entries != preview.entries || report.estimatedBytes != preview.estimatedBytes) {
                cleanup = .failed("The cleanup result differs from the preview. Check the output paths before trying again.")
            } else {
                cleanup = .finished(report)
            }
        } catch {
            guard cleanupSessionID == session else { return }
            cleanup = .failed((error as? XQError)?.errorDescription ?? error.localizedDescription)
        }
        await poll(reloadFinalLog: true)
    }

    public func dismissCleanup() {
        cleanupSessionID = UUID()
        cleanup = .idle
    }
}
