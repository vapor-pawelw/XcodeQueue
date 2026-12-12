import Foundation

extension Diagnostic {
    public var detailText: String {
        [code, message, hint].compactMap { $0 }.joined(separator: "\n")
    }
}

extension QueueStatus {
    public var historyNotice: String? {
        guard let count = omittedHistory, count > 0 else { return nil }
        let jobs = count == 1 ? "completed job" : "completed jobs"
        return "\(count.formatted()) \(jobs) omitted. Run xq status in Terminal for the full history."
    }
}

/// What the user should believe about touching the builder checkout. Derived
/// strictly from CLI fields; "safe" is reported only when `ready_to_edit` is.
public enum EditSafety: Equatable, Sendable {
    case blocked(Diagnostic?)
    case stopping(jobID: String)
    case restoring(jobID: String)
    case busy(jobID: String, phase: JobPhase)
    case poolBusy(count: Int)
    case poolDegraded(Diagnostic?)
    case notPaused
    case awaitingVerification
    case safeToEdit

    public init(_ status: QueueStatus) {
        if status.dispatchHeld == true {
            self = .blocked(status.builder.blockReason); return
        }
        if status.builder.health == .degraded {
            self = .poolDegraded(status.builder.blockReason); return
        }
        if status.builder.health != .healthy || status.builder.blockReason != nil {
            self = .blocked(status.builder.blockReason); return
        }
        let slots = status.builders ?? []
        if let unsafe = slots.first(where: { $0.health != .healthy || $0.blockReason != nil }) {
            self = .poolDegraded(unsafe.blockReason); return
        }
        if status.builder.mode == .pool && status.activeJobs.count > 1 {
            self = .poolBusy(count: status.activeJobs.count); return
        }
        // Even a contradictory in-memory job must not hide a restoration
        // behind a terminal outcome. The wire decoder rejects such pairs.
        if let job = status.activeJob ?? status.jobs.first(where: { $0.isTerminal ? $0.phase != nil : $0.phase != .queued }) {
            switch job.phase {
            case .stopping?: self = .stopping(jobID: job.id)
            case .restoring?: self = .restoring(jobID: job.id)
            default: self = .busy(jobID: job.id, phase: job.phase ?? .unknown("?"))
            }
            return
        }
        // A contradictory response from a custom CLI must never grant edit
        // permission or authorize an upgrade, even if ready_to_edit is true.
        if let id = status.activeJobId ?? status.activeJobIds?.first ?? slots.compactMap(\.activeJobId).first {
            self = .busy(jobID: id, phase: .unknown("active")); return
        }
        guard status.paused else { self = .notPaused; return }
        let verified: Bool
        switch status.builder.mode {
        case .dedicated, .mainWorktree: verified = status.schemaVersion == 1 && slots.isEmpty && !status.builder.path.isEmpty
        case .pool: verified = status.hasConsistentPoolRegistration && slots.allSatisfy(\.checkoutVerified)
        case .unknown: verified = false
        }
        self = status.readyToEdit && verified ? .safeToEdit : .awaitingVerification
    }

    public var isSafeToEdit: Bool { self == .safeToEdit }

    public var headline: String {
        switch self {
        case .blocked: "Builder blocked"
        case .stopping: "Stopping. Not safe to edit"
        case .restoring: "Restoring checkout. Not safe to edit"
        case .busy: "Build in progress"
        case .poolBusy(let count): "\(count) builds in progress"
        case .poolDegraded: "Builder pool degraded"
        case .notPaused: "Accepting jobs"
        case .awaitingVerification: "Paused. Checkout not yet verified"
        case .safeToEdit: "Safe to edit"
        }
    }

    public var detail: String? {
        switch self {
        case .blocked(let d):
            [d?.message, d?.hint].compactMap { $0 }.joined(separator: " ").nilIfEmpty
                ?? "Restoration could not be verified. Do not edit the builder checkout."
        case .stopping: "Waiting for build activity to stop."
        case .restoring: "xq is putting the original checkout back."
        case .poolDegraded(let diagnostic): diagnostic?.message
        case .poolBusy: nil
        case .busy(_, let phase): "Job is \(phase.rawValue.replacingOccurrences(of: "_", with: " "))."
        case .notPaused: "Pause the queue to edit the builder checkout."
        case .awaitingVerification: "xq has not confirmed the checkout is restored."
        case .safeToEdit: "Paused, idle and restored."
        }
    }
}

extension String {
    var nilIfEmpty: String? { isEmpty ? nil : self }
}

public enum OutputFreshness: Equatable, Sendable {
    case notApplicable
    case waitingForFirstOutput
    case fresh(age: TimeInterval)
    /// Informational only. Never a cancellation trigger.
    case stale(age: TimeInterval)
}

public enum Display {
    public static let staleThreshold: TimeInterval = 60

    public static func freshness(of job: Job, now: Date, threshold: TimeInterval = staleThreshold) -> OutputFreshness {
        guard job.phase == .running || job.phase == .stopping else { return .notApplicable }
        guard let last = job.lastOutputAt else { return .waitingForFirstOutput }
        let age = max(0, now.timeIntervalSince(last))
        return age >= threshold ? .stale(age: age) : .fresh(age: age)
    }

    /// Run time for a nonterminal job advances from the instant the CLI
    /// reported it, so the UI ticks without extra CLI calls.
    public static func runSeconds(of job: Job, fetchedAt: Date, now: Date) -> TimeInterval? {
        guard let base = job.runSeconds else { return nil }
        if job.isTerminal || job.phase == .restoring || job.exitedAt != nil { return base }
        return base + max(0, now.timeIntervalSince(fetchedAt))
    }

    public static func queueSeconds(of job: Job, fetchedAt: Date, now: Date) -> TimeInterval {
        job.claimedAt != nil || job.isTerminal ? job.queueSeconds
            : job.queueSeconds + max(0, now.timeIntervalSince(fetchedAt))
    }

    public static func duration(_ seconds: TimeInterval) -> String {
        // A custom CLI can supply a finite Double too large for Int.
        guard seconds >= 0, let s = Int(exactly: seconds.rounded(.down)) else { return "—" }
        if s < 60 { return "\(s)s" }
        if s < 3600 { return "\(s / 60)m \(s % 60)s" }
        return "\(s / 3600)h \((s % 3600) / 60)m"
    }

    public static func bytes(_ n: Int64) -> String {
        ByteCountFormatter.string(fromByteCount: n, countStyle: .file)
    }

    /// Display-only rendering of an argv array. Not for execution.
    public static func commandLine(_ argv: [String]) -> String {
        argv.map { arg in
            arg.isEmpty || arg.contains(where: { $0.isWhitespace || "\"'\\$`".contains($0) })
                ? "\"" + arg.replacingOccurrences(of: "\\", with: "\\\\").replacingOccurrences(of: "\"", with: "\\\"") + "\""
                : arg
        }.joined(separator: " ")
    }

    public static func label(for state: JobState) -> String {
        switch state {
        case .phase(let p): p.rawValue.replacingOccurrences(of: "_", with: " ")
        case .outcome(let o): o.rawValue.replacingOccurrences(of: "_", with: " ")
        }
    }
}

/// What the main window shows in place of the queue. Routine first-time setup
/// (nothing chosen yet, or a repository without a builder) is an empty state
/// with one action. Everything else that stops the queue stays a diagnostic.
public enum QueueScreen: Equatable, Sendable {
    case reading
    case queue
    case needsSetup(SetupReason)
    /// A real failure, with no last-known queue to show.
    case unavailable(XQError)

    public enum SetupReason: Equatable, Sendable {
        case noRepository
        case noBuilder

        public var title: String {
            switch self {
            case .noRepository: "Set up XcodeQueue"
            case .noBuilder: "No queue for this repository yet"
            }
        }

        public var message: String {
            switch self {
            case .noRepository:
                "Choose a repository and XcodeQueue prepares a build queue for it. Nothing changes until you confirm."
            case .noBuilder:
                "XcodeQueue creates a builder for this repository, so queued builds have somewhere to run. Nothing changes until you confirm."
            }
        }
    }
}

extension QueueScreen {
    public init(snapshot: QueueSnapshot?, error: XQError?) {
        if snapshot != nil { self = .queue; return }
        guard let error else { self = .reading; return }
        if error == .notConfigured { self = .needsSetup(.noRepository) }
        else if error.isUnregisteredRepository { self = .needsSetup(.noBuilder) }
        else { self = .unavailable(error) }
    }
}

public struct QueueDiagnostic: Equatable, Sendable {
    public enum Repair: Equatable, Sendable { case chooseRepository, setup, settings, retry }

    public let title: String
    public let explanation: String?
    public let repair: Repair
    public let details: String

    public init(error: XQError) {
        details = error.errorDescription ?? "Queue status unavailable."
        switch error {
        case .notConfigured:
            (title, explanation, repair) = ("Choose a repository", nil, .chooseRepository)
        case .repositoryUnavailable:
            (title, explanation, repair) = ("Repository folder unavailable", "Reconnect the volume or choose another folder.", .chooseRepository)
        case .commandFailed("status", 1, let stderr)
            where stderr.hasPrefix("xq status: not a Git worktree: ")
                && stderr.hasSuffix(". Run this command from a Git working directory"):
            (title, explanation, repair) = ("This folder isn’t a Git worktree", nil, .chooseRepository)
        case _ where error.isUnregisteredRepository:
            (title, explanation, repair) = ("The builder is no longer registered", nil, .setup)
        case .executableUnavailable, .launchFailed:
            (title, explanation, repair) = ("XcodeQueue couldn’t start xq", "Reinstall the app or select a working executable.", .settings)
        case .unsupportedSchema:
            (title, explanation, repair) = ("This version of xq is incompatible", "Update XcodeQueue or choose a compatible xq in Settings.", .settings)
        case .commandFailed(let command, let code, let stderr) where command.hasPrefix("status --json --history-limit "):
            title = "The full queue exceeded the size limit"
            if code == 2 || stderr.contains("history-limit") {
                explanation = "Choose a version of xq that supports --history-limit in Settings."
                repair = .settings
            } else {
                explanation = "xq couldn’t return a shorter history. See Details for the command error."
                repair = .retry
            }
        case .malformedOutput("status", "output exceeded the size limit"):
            (title, explanation, repair) = ("The queue response is too large",
                "Even xq status --json --history-limit 0 exceeded the size limit. Run xq status in Terminal.", .retry)
        case .malformedOutput:
            (title, explanation, repair) = ("XcodeQueue couldn’t read the response from xq", nil, .settings)
        case .timedOut:
            (title, explanation, repair) = ("The queue took too long to respond", nil, .retry)
        default:
            (title, explanation, repair) = ("XcodeQueue couldn’t read the queue", nil, .retry)
        }
    }
}
