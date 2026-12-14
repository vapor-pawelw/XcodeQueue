import Foundation

/// The CLI status versions for single builders and builder pools.
public let supportedStatusSchemaVersions = 1...2

public enum BuilderMode: Equatable, Sendable {
    case dedicated, mainWorktree, pool, unknown(String)
}

public enum BuilderHealth: Equatable, Sendable {
    case healthy, blocked, degraded, unknown(String)
}

public enum JobPhase: Equatable, Sendable {
    case queued, staging, checkingAssets, running, stopping, restoring, unknown(String)
}

public enum JobOutcome: Equatable, Sendable {
    case succeeded, failed, cancelled, timedOut, unknown(String)
}

private func decodeString<T>(_ decoder: Decoder, _ map: (String) -> T) throws -> T {
    map(try decoder.singleValueContainer().decode(String.self))
}

extension BuilderMode: Codable {
    public var rawValue: String {
        switch self {
        case .dedicated: "dedicated"
        case .pool: "dedicated_pool"
        case .mainWorktree: "main_worktree"
        case .unknown(let s): s
        }
    }
    public init(from decoder: Decoder) throws {
        self = try decodeString(decoder) {
            switch $0 {
            case "dedicated": .dedicated
            case "dedicated_pool": .pool
            case "main_worktree": .mainWorktree
            default: .unknown($0)
            }
        }
    }
    public func encode(to encoder: Encoder) throws {
        var c = encoder.singleValueContainer(); try c.encode(rawValue)
    }
}

extension BuilderHealth: Codable {
    public var rawValue: String {
        switch self {
        case .healthy: "healthy"
        case .degraded: "degraded"
        case .blocked: "blocked"
        case .unknown(let s): s
        }
    }
    public init(from decoder: Decoder) throws {
        self = try decodeString(decoder) {
            switch $0 {
            case "healthy": .healthy
            case "degraded": .degraded
            case "blocked": .blocked
            default: .unknown($0)
            }
        }
    }
    public func encode(to encoder: Encoder) throws {
        var c = encoder.singleValueContainer(); try c.encode(rawValue)
    }
}

extension JobPhase: Codable {
    public var rawValue: String {
        switch self {
        case .queued: "queued"
        case .staging: "staging"
        case .checkingAssets: "checking_assets"
        case .running: "running"
        case .stopping: "stopping"
        case .restoring: "restoring"
        case .unknown(let s): s
        }
    }
    public init(from decoder: Decoder) throws {
        self = try decodeString(decoder) {
            switch $0 {
            case "queued": .queued
            case "staging": .staging
            case "checking_assets": .checkingAssets
            case "running": .running
            case "stopping": .stopping
            case "restoring": .restoring
            default: .unknown($0)
            }
        }
    }
    public func encode(to encoder: Encoder) throws {
        var c = encoder.singleValueContainer(); try c.encode(rawValue)
    }
}

extension JobOutcome: Codable {
    public var rawValue: String {
        switch self {
        case .succeeded: "succeeded"
        case .failed: "failed"
        case .cancelled: "cancelled"
        case .timedOut: "timed_out"
        case .unknown(let s): s
        }
    }
    public init(from decoder: Decoder) throws {
        self = try decodeString(decoder) {
            switch $0 {
            case "succeeded": .succeeded
            case "failed": .failed
            case "cancelled": .cancelled
            case "timed_out": .timedOut
            default: .unknown($0)
            }
        }
    }
    public func encode(to encoder: Encoder) throws {
        var c = encoder.singleValueContainer(); try c.encode(rawValue)
    }
}

public struct Diagnostic: Codable, Equatable, Sendable {
    public var code: String
    public var message: String
    public var hint: String?
    public init(code: String, message: String, hint: String? = nil) {
        self.code = code; self.message = message; self.hint = hint
    }
}

public struct AssetDiagnostic: Codable, Equatable, Sendable {
    public var path: String
    public var objectId: String
    public var code: String
    public var message: String
    public var hint: String?
}

public struct BuilderStatus: Codable, Equatable, Sendable {
    public var mode: BuilderMode
    public var path: String
    public var health: BuilderHealth
    public var blockReason: Diagnostic?
}

/// A job is either nonterminal (`phase`) or finished (`outcome`).
public enum JobState: Equatable, Sendable {
    case phase(JobPhase)
    case outcome(JobOutcome)
}

public struct Job: Codable, Equatable, Identifiable, Sendable {
    public var id: String
    public var controlToken: String?
    public var sequence: UInt64
    public var phase: JobPhase?
    public var outcome: JobOutcome?
    public var commit: String
    public var branch: String
    public var submittedTitle: String?
    public var branchAlias: String?
    public var purpose: String?
    public var sourcePath: String
    public var sourceMode: String?
    public var workingDir: String?
    public var isolated: Bool?
    public var argv: [String]
    public var admittedAt: Date
    public var claimedAt: Date?
    public var startedAt: Date?
    public var exitedAt: Date?
    public var finishedAt: Date?
    public var lastOutputAt: Date?
    public var queueSeconds: Double
    public var runSeconds: Double?
    public var exitCode: Int?
    public var diagnostic: Diagnostic?
    public var assetDiagnostics: [AssetDiagnostic]?

    /// Decoded jobs have exactly one of phase or outcome.
    public var state: JobState {
        if let outcome { return .outcome(outcome) }
        return .phase(phase ?? .unknown("missing"))
    }
    public var isTerminal: Bool { outcome != nil }
    public var shortCommit: String { String(commit.prefix(8)) }

    public init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        id = try c.decode(String.self, forKey: .id)
        controlToken = try c.decodeIfPresent(String.self, forKey: .controlToken)
        sequence = try c.decode(UInt64.self, forKey: .sequence)
        phase = try c.decodeIfPresent(JobPhase.self, forKey: .phase)
        outcome = try c.decodeIfPresent(JobOutcome.self, forKey: .outcome)
        guard (phase == nil) != (outcome == nil) else {
            throw DecodingError.dataCorruptedError(
                forKey: .phase, in: c, debugDescription: "expected exactly one of phase or outcome")
        }
        commit = try c.decode(String.self, forKey: .commit)
        branch = try c.decodeIfPresent(String.self, forKey: .branch) ?? ""
        // Labels are optional display metadata. A missing or malformed label
        // from a custom CLI must not prevent the rest of the queue loading.
        func label(_ key: CodingKeys, limit: Int) -> String? {
            guard let raw = try? c.decode(String.self, forKey: key) else { return nil }
            let text = raw.trimmingCharacters(in: .whitespacesAndNewlines)
            guard !text.isEmpty, text.unicodeScalars.count <= limit,
                  text.unicodeScalars.allSatisfy({ !$0.properties.isBidiControl
                      && $0.properties.generalCategory != .control
                      && !CharacterSet.newlines.contains($0) }) else { return nil }
            return text
        }
        submittedTitle = label(.submittedTitle, limit: 120)
        branchAlias = label(.branchAlias, limit: 80)
        purpose = label(.purpose, limit: 320)
        sourcePath = try c.decode(String.self, forKey: .sourcePath)
        sourceMode = try c.decodeIfPresent(String.self, forKey: .sourceMode)
        workingDir = try c.decodeIfPresent(String.self, forKey: .workingDir)
        isolated = try c.decodeIfPresent(Bool.self, forKey: .isolated)
        argv = try c.decode([String].self, forKey: .argv)
        admittedAt = try c.decode(Date.self, forKey: .admittedAt)
        claimedAt = try c.decodeIfPresent(Date.self, forKey: .claimedAt)
        startedAt = try c.decodeIfPresent(Date.self, forKey: .startedAt)
        exitedAt = try c.decodeIfPresent(Date.self, forKey: .exitedAt)
        finishedAt = try c.decodeIfPresent(Date.self, forKey: .finishedAt)
        lastOutputAt = try c.decodeIfPresent(Date.self, forKey: .lastOutputAt)
        queueSeconds = try c.decode(Double.self, forKey: .queueSeconds)
        runSeconds = try c.decodeIfPresent(Double.self, forKey: .runSeconds)
        exitCode = try c.decodeIfPresent(Int.self, forKey: .exitCode)
        diagnostic = try c.decodeIfPresent(Diagnostic.self, forKey: .diagnostic)
        assetDiagnostics = try c.decodeIfPresent([AssetDiagnostic].self, forKey: .assetDiagnostics)
    }

    private enum CodingKeys: String, CodingKey {
        case id, controlToken, sequence, phase, outcome, commit, branch, sourcePath, argv, admittedAt
        case submittedTitle = "title", branchAlias = "branchLabel", purpose = "description"
        case sourceMode, workingDir, isolated
        case claimedAt, startedAt, exitedAt, finishedAt, lastOutputAt
        case queueSeconds, runSeconds, exitCode, diagnostic, assetDiagnostics
    }
}

public struct BuilderSlotStatus: Codable, Equatable, Identifiable, Sendable {
    public var id: String
    public var path: String
    public var outputDir: String?
    public var health: BuilderHealth
    public var checkoutVerified: Bool
    public var activeJobId: String?
    public var blockReason: Diagnostic?
}

public struct QueueStatus: Codable, Equatable, Sendable {
    public var schemaVersion: Int
    public var guardedAbort: Bool?
    public var guardedCancel: Bool?
    /// Supplied only by CLIs that check pause and resume inside the queue transaction.
    public var queueToken: String?
    public var paused: Bool
    public var builder: BuilderStatus
    public var readyToEdit: Bool
    public var activeJobId: String?
    public var activeJobIds: [String]?
    public var builders: [BuilderSlotStatus]?
    public var dispatchHeld: Bool?
    /// Completed jobs left out by xq. Older and complete reports omit this field.
    public var omittedHistory: UInt?
    public var jobs: [Job]

    /// Slot 1 is the original dedicated registration. Its path must agree with
    /// the summary used by setup to identify the builder across an upgrade.
    var hasConsistentPoolRegistration: Bool {
        guard schemaVersion == 2, builder.mode == .pool, let slots = builders, slots.count == 2 else { return false }
        // xq emits clean absolute paths. Reject aliases such as "/builder/."
        // without asking the filesystem on each refresh.
        return slots[0].id == "slot-1" && slots[1].id == "slot-2"
            && slots[0].path == builder.path && slots[1].path != builder.path
            && slots.allSatisfy { slot in
                slot.path.hasPrefix("/") && !slot.path.utf8.contains(0)
                    && slot.path.dropFirst().split(separator: "/", omittingEmptySubsequences: false)
                        .allSatisfy { !$0.isEmpty && $0 != "." && $0 != ".." }
            }
    }

    public var activeJobs: [Job] {
        let ids = Set(activeJobIds ?? [activeJobId].compactMap { $0 })
        guard !ids.isEmpty else { return [] }
        return jobs.filter { ids.contains($0.id) }
    }

    public var activeJob: Job? {
        let jobs = activeJobs
        return jobs.count == 1 ? jobs.first : nil
    }
}

public struct SingleJobStatus: Codable, Equatable, Sendable {
    public var schemaVersion: Int
    public var job: Job
}

/// Older xq versions can still provide a read-only preview without a token.
public struct CleanReport: Codable, Equatable, Sendable {
    public struct Entry: Codable, Equatable, Sendable, Identifiable {
        public var path: String
        public var bytes: Int64?
        public var kind: String?
        public var id: String { path }
    }
    public struct Failure: Codable, Equatable, Sendable, Identifiable {
        public var path: String
        public var message: String
        public var id: String { path }
    }
    public var schemaVersion: Int?
    public var applied: Bool?
    public var previewToken: String?
    public var estimatedBytes: Int64
    public var entries: [Entry]
    public var failures: [Failure]
    /// Also preserve stderr on partial applies, including any lease diagnostic.
    public internal(set) var applyDiagnostic: String?

    static func usableToken(_ token: String) -> Bool {
        !token.isEmpty && !token.hasPrefix("-") && !token.contains("\0") && !token.contains(where: \.isWhitespace)
    }

    public init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        schemaVersion = try c.decodeIfPresent(Int.self, forKey: .schemaVersion)
        applied = try c.decodeIfPresent(Bool.self, forKey: .applied)
        previewToken = try c.decodeIfPresent(String.self, forKey: .previewToken)
        entries = try c.decodeIfPresent([Entry].self, forKey: .entries) ?? []
        failures = try c.decodeIfPresent([Failure].self, forKey: .failures) ?? []
        if let estimate = try c.decodeIfPresent(Int64.self, forKey: .estimatedBytes) {
            estimatedBytes = estimate
        } else {
            estimatedBytes = try entries.reduce(Int64.zero) { total, entry in
                let (next, overflow) = total.addingReportingOverflow(entry.bytes ?? 0)
                guard !overflow else {
                    throw DecodingError.dataCorruptedError(forKey: .entries, in: c, debugDescription: "cleanup size overflow")
                }
                return next
            }
        }
    }

    private enum CodingKeys: String, CodingKey {
        case schemaVersion, applied, previewToken, estimatedBytes, entries, failures
    }
}

public enum XQDecoding {
    // Immutable, Sendable styles can be shared by concurrent status reads.
    // Older macOS versions require the style to match the fractional part.
    private static let wholeSeconds = Date.ISO8601FormatStyle()
    private static let fractionalSeconds = Date.ISO8601FormatStyle(includingFractionalSeconds: true)

    /// RFC 3339 timestamps, including the CLI's variable-width nanoseconds.
    public static func parseDate(_ s: String) -> Date? {
        let style = s.utf8.contains(UInt8(ascii: ".")) ? fractionalSeconds : wholeSeconds
        return try? style.parse(s)
    }

    public static func decoder() -> JSONDecoder {
        let d = JSONDecoder()
        d.keyDecodingStrategy = .convertFromSnakeCase
        d.dateDecodingStrategy = .custom { decoder in
            let s = try decoder.singleValueContainer().decode(String.self)
            guard let date = parseDate(s) else {
                throw DecodingError.dataCorrupted(.init(
                    codingPath: decoder.codingPath, debugDescription: "bad timestamp \(s)"))
            }
            return date
        }
        return d
    }
}
