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
    public private(set) var isRefreshing = false
    public private(set) var actionInFlight = false
    public private(set) var actionError: String?

    public var selectedJobID: String? {
        didSet { if selectedJobID != oldValue { logText = nil; logError = nil } }
    }
    public private(set) var logText: String?
    public private(set) var logError: String?
    public private(set) var cleanup: CleanupState = .idle
    // Settings equality alone cannot detect a switch away and back.
    public private(set) var cleanupSessionID = UUID()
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
        guard connectionError == nil else { return "Reconnect to the queue before cleaning." }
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
        guard status.readyToEdit else {
            return isPool ? "Wait for the pool checkouts to be verified." : "Wait for the builder checkout to be verified."
        }
        return nil
    }

    public func updateSettings(_ new: GUISettings) {
        if settings.repositoryPath != new.repositoryPath || settings.cliPath != new.cliPath {
            selectedJobID = nil
        }
        pendingConfirmation = nil
        settings = new
        snapshot = nil
        connectionError = nil
        dismissCleanup()
        Task { await refresh() }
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
            if settings != requestedSettings { Task { await refresh() } }
        }
        do {
            let client = try requestedSettings.makeClient(runner: runnerFactory())
            let status = try await client.queueStatus()
            guard requestedSettings == settings else { return }
            let folder = requestedSettings.repositoryPath
            let worktree = WorktreeScope.resolve(folder)?.root ?? folder
            snapshot = QueueSnapshot(status: status, fetchedAt: now(), worktreePath: worktree)
            lastSuccessfulRefresh = now()
            connectionError = nil
            if let pendingConfirmation, !canConfirm(pendingConfirmation, status: status) { dismissConfirmation() }
            if selectedJob == nil { selectedJobID = status.activeJobs.first?.id }
            await refreshLogs(client: client)
        } catch {
            if requestedSettings == settings {
                connectionError = (error as? XQError) ?? .launchFailed(error.localizedDescription)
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
            latest = try await client.queueStatus()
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

    private func perform(_ action: @Sendable (XQClient) async throws -> Void) async {
        guard !actionInFlight else { return }
        actionInFlight = true
        actionError = nil
        defer { actionInFlight = false }
        do {
            try await action(try settings.makeClient(runner: runnerFactory()))
        } catch {
            actionError = (error as? XQError)?.errorDescription ?? error.localizedDescription
        }
        await refresh()
    }

    public func clearActionError() { actionError = nil }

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
        await refresh()
    }

    public func dismissCleanup() {
        cleanupSessionID = UUID()
        cleanup = .idle
    }
}
