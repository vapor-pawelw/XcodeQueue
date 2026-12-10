import Foundation

/// What the user should believe about touching the builder checkout. Derived
/// strictly from CLI fields; "safe" is reported only when `ready_to_edit` is.
public enum EditSafety: Equatable, Sendable {
    case blocked(Diagnostic?)
    case stopping(jobID: String)
    case restoring(jobID: String)
    case busy(jobID: String, phase: JobPhase)
    case notPaused
    case awaitingVerification
    case safeToEdit

    public init(_ status: QueueStatus) {
        if status.builder.health != .healthy {
            self = .blocked(status.builder.blockReason); return
        }
        if let job = status.activeJob ?? status.jobs.first(where: { $0.phase == .stopping || $0.phase == .restoring }) {
            switch job.phase {
            case .stopping?: self = .stopping(jobID: job.id)
            case .restoring?: self = .restoring(jobID: job.id)
            default: self = .busy(jobID: job.id, phase: job.phase ?? .unknown("?"))
            }
            return
        }
        if status.readyToEdit { self = .safeToEdit; return }
        self = status.paused ? .awaitingVerification : .notPaused
    }

    public var isSafeToEdit: Bool { self == .safeToEdit }

    public var headline: String {
        switch self {
        case .blocked: "Builder blocked"
        case .stopping: "Stopping. Not safe to edit"
        case .restoring: "Restoring checkout. Not safe to edit"
        case .busy: "Build in progress"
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
        if job.isTerminal || job.phase == .restoring { return base }
        return base + max(0, now.timeIntervalSince(fetchedAt))
    }

    public static func queueSeconds(of job: Job, fetchedAt: Date, now: Date) -> TimeInterval {
        job.claimedAt != nil || job.isTerminal ? job.queueSeconds
            : job.queueSeconds + max(0, now.timeIntervalSince(fetchedAt))
    }

    public static func duration(_ seconds: TimeInterval) -> String {
        let s = Int(seconds.rounded(.down))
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
