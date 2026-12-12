import Foundation
import Observation

public struct QueueSnapshot: Equatable, Sendable {
    public var status: QueueStatus
    public var fetchedAt: Date
    public var worktreePath: String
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
        case cancelActive, abortAndPause, abortCurrentAndPause
    }

    public let id = UUID()
    public let action: Action
    public let jobID: String
    fileprivate let settings: GUISettings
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
    public private(set) var actionError: String?

    public var selectedJobID: String? {
        didSet { if selectedJobID != oldValue { resetLogs() } }
    }
    public private(set) var logText: String?
    public private(set) var logError: String?
    public private(set) var cleanup: CleanupState = .idle
    public private(set) var pendingConfirmation: PendingConfirmation?

    public var logTail = 200 {
        didSet { if logTail != oldValue { resetLogs() } }
    }
    public var pollInterval: Duration = .seconds(2)

    private let runnerFactory: @Sendable () -> any CommandRunning
    private let now: @Sendable () -> Date
    private var pollTask: Task<Void, Never>?
    private var refreshTask: Task<Void, Never>?
    private var mutation: (repository: String, task: Task<Void, Never>)?
    private var needsFreshStatus = false
    @ObservationIgnored private var settingsGeneration = 0
    private var historyWindow = XQClient.History.full
    @ObservationIgnored private var refreshGeneration = 0
    // The refresh may follow a selection change. Only the individual read
    // needs cancelling when the selected job or tail changes.
    @ObservationIgnored private var logRefreshTask: Task<Void, Never>?
    @ObservationIgnored private var logRead: Task<String, Error>?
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

    public var queuedJobs: [Job] { status?.jobs.filter { $0.phase == .queued } ?? [] }
    public var runningJobs: [Job] {
        status?.jobs.filter { !$0.isTerminal && $0.phase != .queued } ?? []
    }
    /// Completed jobs, newest first. Their outcome, diagnostics and output stay available.
    public var historyJobs: [Job] { (status?.jobs.filter(\.isTerminal) ?? []).reversed() }

    public func canCancel(_ job: Job) -> Bool {
        guard connectionError == nil else { return false }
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
        // A -> B -> A must invalidate both of the previous reads. Don't make
        // the new repository wait for a slow or unreachable old one.
        settingsGeneration += 1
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
        pendingConfirmation = nil
        settings = new
        snapshot = nil
        lastSuccessfulRefresh = nil
        connectionError = nil
        actionError = nil
        cleanup = .idle
        if pollTask != nil {
            stopPolling()
            startPolling()
        }
        _ = beginRefresh()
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

    /// Explicit refresh (including Command-R) retries full history and even a
    /// completed log. Let an in-flight limited poll finish before retrying.
    public func refresh() async {
        if historyWindow != .full, let refreshTask {
            let generation = settingsGeneration
            await refreshTask.value
            guard generation == settingsGeneration else { return }
        }
        historyWindow = .full
        await poll(reloadFinalLog: true)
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
    }

    private func beginRefresh() -> Task<Void, Never> {
        if let refreshTask { return refreshTask }
        let generation = refreshGeneration
        // All waiters share one read started after the command returns, even
        // on refusal. A switch to a different repository can read immediately.
        let command = mutation?.repository == settings.repositoryPath ? mutation?.task : nil
        let task = Task {
            await command?.value
            guard generation == refreshGeneration else { return }
            await loadQueue(generation: generation)
            if generation == refreshGeneration { refreshTask = nil }
        }
        refreshTask = task
        return task
    }

    // Keep the full status decode and filesystem walk off the UI executor.
    #if compiler(>=6.2)
    @concurrent
    #endif
    private nonisolated static func readQueue(
        _ client: XQClient, folder: String, history: inout XQClient.History
    ) async throws -> (QueueStatus, String) {
        let status = try await client.queueStatus(history: &history)
        try Task.checkCancellation()
        return (status, WorktreeScope.resolve(folder)?.root ?? folder)
    }

    private func loadQueue(generation: Int) async {
        // Never share mutable request state across a settings change.
        var history = historyWindow
        do {
            let client = try settings.makeClient(runner: runnerFactory())
            let (status, worktree) = try await Self.readQueue(
                client, folder: settings.repositoryPath, history: &history)
            guard generation == refreshGeneration else { return }
            historyWindow = history
            let fetchedAt = now()
            let previous = selectedJob
            snapshot = QueueSnapshot(status: status, fetchedAt: fetchedAt, worktreePath: worktree)
            lastSuccessfulRefresh = fetchedAt
            connectionError = nil
            needsFreshStatus = false
            if let pendingConfirmation, !canConfirm(pendingConfirmation, status: status) { dismissConfirmation() }
            updateSelection(previous: previous, client: client)
        } catch {
            guard generation == refreshGeneration else { return }
            logRead?.cancel()
            historyWindow = history
            connectionError = (error as? XQError) ?? .launchFailed(error.localizedDescription)
            dismissConfirmation()
        }
    }

    private func updateSelection(previous: Job?, client: XQClient) {
        if let job = selectedJob {
            if previous?.admittedAt != job.admittedAt {
                // A reused ID belongs to a different job, even if its first
                // log read fails. Never carry the previous output across.
                resetLogs()
            } else if previous.flatMap(FinalLog.init) != FinalLog(job) {
                // A read started while running cannot supply final output.
                logRead?.cancel()
            }
        } else {
            selectedJobID = status?.activeJobs.first?.id
        }
        guard logRefreshTask == nil, selectedJobID != nil else { return }
        logRefreshTask = Task {
            await refreshLogs(client: client)
            if !Task.isCancelled { logRefreshTask = nil }
        }
    }

    private func resetLogs() {
        logRead?.cancel()
        finalLog = nil
        logText = nil
        logError = nil
    }

    private func refreshLogs(client: XQClient) async {
        // Serialize reads for this repository. Follow one selection change
        // immediately, then let the next poll pick up further changes.
        for _ in 0..<2 {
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
            guard !read.isCancelled else { continue }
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

    public func cancel(_ job: Job) async {
        guard canCancel(job), pendingConfirmation == nil, !actionInFlight else { return }
        // Cancelling the active job interrupts a build, so ask first.
        if status?.activeJobs.contains(where: { $0.id == job.id }) == true {
            pendingConfirmation = PendingConfirmation(action: .cancelActive, jobID: job.reference, settings: settings)
            return
        }
        await perform { try await $0.cancel(job.reference) }
    }

    public func pause() async { await perform { try await $0.pause() } }
    public func resume() async { await perform { try await $0.resume() } }

    public func requestAbortAndPause() {
        guard let job = abortTarget, let status, canAbortAndPause,
              pendingConfirmation == nil, !actionInFlight else { return }
        let action: PendingConfirmation.Action = status.guardedAbort == true ? .abortAndPause : .abortCurrentAndPause
        pendingConfirmation = PendingConfirmation(action: action, jobID: job.reference, settings: settings)
    }

    public func confirm(_ confirmation: PendingConfirmation) async {
        guard pendingConfirmation == confirmation, !actionInFlight, canConfirm(confirmation, status: status) else { return }
        await perform { try await self.confirm(confirmation, client: $0) }
    }

    private func confirm(_ confirmation: PendingConfirmation, client: XQClient) async throws {
        let latest: QueueStatus
        do {
            var history = historyWindow
            latest = try await client.queueStatus(history: &history)
        } catch {
            guard pendingConfirmation == confirmation else { return }
            dismissConfirmation()
            throw error
        }
        guard pendingConfirmation == confirmation else { return }
        dismissConfirmation()
        guard canConfirm(confirmation, status: latest) else { return }
        switch confirmation.action {
        case .cancelActive: try await client.cancel(confirmation.jobID)
        case .abortAndPause: try await client.pauseIfActive(confirmation.jobID)
        case .abortCurrentAndPause: try await client.pause(abort: true)
        }
    }

    private func canConfirm(_ confirmation: PendingConfirmation, status: QueueStatus?) -> Bool {
        guard confirmation.settings == settings,
              let status, let job = status.activeJobs.first(where: { $0.reference == confirmation.jobID }),
              job.phase != .queued, canCancel(job) else { return false }
        switch confirmation.action {
        case .cancelActive: return true
        case .abortAndPause: return status.guardedAbort == true
        case .abortCurrentAndPause: return status.guardedAbort != true
        }
    }

    public func dismissConfirmation() { pendingConfirmation = nil }

    private func perform(_ action: @escaping @Sendable (XQClient) async throws -> Void) async {
        guard !actionInFlight else { return }
        let generation = settingsGeneration
        invalidateRefresh()
        actionError = nil
        // The command has its own lifetime. Invalidating a read must never
        // cancel an already-dispatched mutation or retarget it to new settings.
        let task = Task {
            guard generation == settingsGeneration else { return }
            do {
                try await action(try settings.makeClient(runner: runnerFactory()))
            } catch {
                guard generation == settingsGeneration else { return }
                actionError = (error as? XQError)?.errorDescription ?? error.localizedDescription
            }
        }
        mutation = (settings.repositoryPath, task)
        await beginRefresh().value
        mutation = nil
    }

    public func clearActionError() { actionError = nil }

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
        await poll(reloadFinalLog: true)
    }

    public func dismissCleanup() { cleanup = .idle }
}
