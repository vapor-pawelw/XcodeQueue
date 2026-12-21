import Foundation

/// Every operation the GUI can ask of the CLI. The GUI reads and controls queue
/// state only through these commands.
public enum XQCommand: Equatable, Sendable {
    case version
    case doctor
    case bazelReport(String)
    case agentStatus
    case status
    case limitedStatus(historyLimit: Int)
    case jobStatus(String)
    case logs(String, tail: Int)
    case cancel(String, ifJob: String? = nil)
    case cancelIfQueued(String, ifJob: String? = nil)
    case pause(abort: Bool)
    case pauseIfActive(String, ifJob: String? = nil)
    case resume
    case setPaused(Bool, ifQueue: String)
    case cleanPreview
    case cleanApply(ifPreview: String)

    /// The argv after the executable path.
    public var arguments: [String] {
        switch self {
        case .version: ["--version"]
        case .doctor: ["doctor", "--json"]
        case .bazelReport(let id): ["doctor", "--bazel", id, "--json"]
        case .agentStatus: ["agents", "--json"]
        case .status: ["status", "--json"]
        case .limitedStatus(let limit): ["status", "--json", "--history-limit", String(limit)]
        case .jobStatus(let id): ["status", id, "--json"]
        case .logs(let id, let tail): ["logs", id, "--tail", String(tail)]
        case .cancel(let id, let token): ["cancel", id] + Self.jobGuard(token)
        case .cancelIfQueued(let id, let token): ["cancel", id, "--if-queued"] + Self.jobGuard(token)
        case .pause(let abort): abort ? ["pause", "--abort"] : ["pause"]
        case .pauseIfActive(let id, let token): ["pause", "--abort", "--if-active", id] + Self.jobGuard(token)
        case .resume: ["resume"]
        case .setPaused(let paused, let token): [paused ? "pause" : "resume", "--if-queue", token]
        case .cleanPreview: ["clean", "--json"]
        case .cleanApply(let token): ["clean", "--apply", "--if-preview", token, "--json"]
        }
    }

    private static func jobGuard(_ token: String?) -> [String] {
        token.map { ["--if-job", $0] } ?? []
    }

    var jobID: String? {
        switch self {
        case .bazelReport(let id), .jobStatus(let id), .logs(let id, _), .cancel(let id, _), .cancelIfQueued(let id, _), .pauseIfActive(let id, _): id
        default: nil
        }
    }
}

public enum XQError: Error, Equatable, Sendable, LocalizedError {
    /// No repository has been chosen yet. A missing executable is its own
    /// error, so a real problem with `xq` is never mistaken for routine setup.
    case notConfigured
    case executableUnavailable(path: String)
    case repositoryUnavailable(path: String)
    case worktreeChanged
    case launchFailed(String)
    case timedOut(command: String)
    /// The CLI ran and rejected the request (not registered, refused, ...).
    case commandFailed(command: String, exitCode: Int32, stderr: String)
    case unsupportedSchema(found: Int)
    case malformedOutput(command: String, detail: String)
    case invalidJobID(String)

    /// xq emits this specific result before a job has created a log file.
    var isMissingJobLog: Bool {
        guard case .commandFailed(let command, 1, let stderr) = self, command.hasPrefix("logs ") else { return false }
        return stderr.hasPrefix("xq logs: job log is unavailable. Check xq status ")
            && stderr.hasSuffix(" for the job phase and diagnostics")
    }

    public var errorDescription: String? {
        switch self {
        case .notConfigured:
            "Choose a repository to get started."
        case .executableUnavailable(let p) where p.isEmpty:
            "No xq executable is available. Reinstall the app, or choose an xq under Advanced in Settings."
        case .executableUnavailable(let p):
            "The xq executable was not found or is not executable at \(p). Reinstall the app, or choose another xq under Advanced in Settings."
        case .repositoryUnavailable(let p):
            "The repository folder \(p) is unavailable. Check that it exists and is mounted."
        case .worktreeChanged:
            "The repository changed. Check the selected worktree and refresh the queue before trying again."
        case .launchFailed(let m): "Could not launch xq: \(m)"
        case .timedOut(let c): "xq \(c) did not finish in time."
        case .commandFailed(let c, let code, let err):
            "xq \(c) failed (exit \(code))" + (err.isEmpty ? "." : ": \(err)")
        case .unsupportedSchema(let v):
            "xq reported status schema version \(v), but this app supports versions 1 and 2. Update the GUI or xq."
        case .malformedOutput(let c, let d): "xq \(c) returned output this app could not read: \(d)"
        case .invalidJobID(let id): "Refusing to pass job ID \"\(id)\" to xq."
        }
    }
}

public struct XQClient: Sendable {
    public var executable: URL
    public var repository: URL
    public var runner: any CommandRunning
    public var timeout: TimeInterval

    public init(
        executable: URL, repository: URL,
        runner: any CommandRunning = ProcessCommandRunner(), timeout: TimeInterval = 20
    ) {
        self.executable = executable; self.repository = repository
        self.runner = runner; self.timeout = timeout
    }

    public func queueStatus() async throws -> QueueStatus {
        var history = History.full
        return try await queueStatus(history: &history)
    }

    enum History: Sendable { case full, recent, liveOnly }

    /// Only a successful, cut report narrows the next request. Remember that
    /// size even if the smaller request fails, so a poll won't repeat it.
    func queueStatus(history: inout History) async throws -> QueueStatus {
        while true {
            try Task.checkCancellation()
            let command: XQCommand = switch history {
            case .full: .status
            case .recent: .limitedStatus(historyLimit: 100)
            case .liveOnly: .limitedStatus(historyLimit: 0)
            }
            let result = try await execute(command)
            if result.truncated, history != .liveOnly {
                history = history == .full ? .recent : .liveOnly
                continue
            }
            let status = try decodeQueue(result, limited: history != .full)
            if (status.omittedHistory ?? 0) == 0 { history = .full }
            return status
        }
    }

    private func decodeQueue(_ result: CommandResult, limited: Bool) throws -> QueueStatus {
        let response: StatusResponse<QueueStatus> = try decode(result, command: "status")
        let status = response.value
        if let token = status.queueToken, !CleanReport.usableToken(token) {
            throw XQError.malformedOutput(command: "status", detail: "invalid queue control token")
        }
        // A compatibility field must never hide an active job just because
        // a second, empty list is present in the same response.
        if let one = status.activeJobId, let many = status.activeJobIds, many != [one] {
            throw XQError.malformedOutput(command: "status", detail: "conflicting active job references")
        }
        if status.schemaVersion == 2 || status.builder.mode == .pool || status.builders?.isEmpty == false,
           !status.hasConsistentPoolRegistration {
            throw XQError.malformedOutput(
                command: "status", detail: "missing or inconsistent builder slots. Check the original builder path and slot-1 in xq status --json.")
        }
        // A history limit can never remove an active job. Don't give edit
        // clearance or enable controls on an incomplete report.
        if limited {
            let ids = status.activeJobIds ?? [status.activeJobId].compactMap { $0 }
            let running = status.jobs.filter { !$0.isTerminal && $0.phase != .queued }
            let slots = status.builders?.compactMap(\.activeJobId) ?? ids
            let unique = Set(ids)
            guard ids.count == unique.count, slots.count == ids.count, running.count == ids.count,
                  Set(running.map(\.id)) == unique, Set(slots) == unique else {
                throw XQError.malformedOutput(command: "status", detail: "inconsistent active jobs in limited status")
            }
        }
        return status
    }

    public func jobStatus(_ id: String) async throws -> Job {
        let response: StatusResponse<SingleJobStatus> = try decode(
            try await execute(.jobStatus(id)), command: "status")
        return response.value.job
    }

    /// Bounded tail of captured output as plain text.
    public func logs(_ id: String, tail: Int = 200) async throws -> String {
        let result = try await execute(.logs(id, tail: tail))
        guard !result.truncated else {
            throw XQError.malformedOutput(command: "logs", detail: "output exceeded the size limit")
        }
        return result.stdoutString
    }

    public func cancel(_ id: String, ifJob token: String? = nil) async throws {
        _ = try await execute(.cancel(id, ifJob: token))
    }
    public func cancelIfQueued(_ id: String, ifJob token: String? = nil) async throws {
        _ = try await execute(.cancelIfQueued(id, ifJob: token))
    }
    public func pause(abort: Bool = false) async throws { _ = try await execute(.pause(abort: abort)) }
    public func pauseIfActive(_ id: String, ifJob token: String? = nil) async throws {
        _ = try await execute(.pauseIfActive(id, ifJob: token))
    }
    public func resume() async throws { _ = try await execute(.resume) }

    public func cleanPreview() async throws -> CleanReport {
        let report: CleanReport = try decode(try await execute(.cleanPreview), command: "clean")
        guard report.applied != true, report.schemaVersion == nil || report.schemaVersion == 1,
              report.estimatedBytes >= 0, report.entries.allSatisfy({ !$0.path.isEmpty && ($0.bytes ?? 0) >= 0 }),
              Set(report.entries.map(\.path)).count == report.entries.count else {
            throw XQError.malformedOutput(command: "clean", detail: "expected a cleanup preview")
        }
        return report
    }

    public func cleanApply(ifPreview token: String) async throws -> CleanReport {
        guard CleanReport.usableToken(token) else {
            throw XQError.malformedOutput(command: "clean", detail: "invalid preview token")
        }
        let result = try await execute(.cleanApply(ifPreview: token))
        let command = "clean --apply"
        if result.exitCode != 0 {
            let diagnostic = result.stderrString.trimmingCharacters(in: .whitespacesAndNewlines)
            guard var partial: CleanReport = try? decode(result, command: command),
                  partial.schemaVersion == 1, partial.applied == true, !partial.failures.isEmpty else {
                throw XQError.commandFailed(command: command, exitCode: result.exitCode, stderr: diagnostic)
            }
            partial.applyDiagnostic = diagnostic.isEmpty ? nil : diagnostic
            return partial
        }
        let report: CleanReport = try decode(result, command: command)
        guard report.schemaVersion == 1, report.applied == true else {
            throw XQError.malformedOutput(command: command, detail: "expected a cleanup result")
        }
        return report
    }

    func execute(_ command: XQCommand) async throws -> CommandResult {
        if let id = command.jobID, id.isEmpty || id.hasPrefix("-") { throw XQError.invalidJobID(id) }
        var isDir: ObjCBool = false
        guard FileManager.default.isExecutableFile(atPath: executable.path) else {
            throw XQError.executableUnavailable(path: executable.path)
        }
        guard FileManager.default.fileExists(atPath: repository.path, isDirectory: &isDir), isDir.boolValue else {
            throw XQError.repositoryUnavailable(path: repository.path)
        }
        let name: String
        if case .limitedStatus = command {
            name = command.arguments.joined(separator: " ")
        } else {
            name = command.arguments.prefix { !$0.hasPrefix("-") }.joined(separator: " ")
        }
        let result: CommandResult
        do {
            result = try await runner.run(
                executable: executable, arguments: command.arguments,
                workingDirectory: repository, timeout: timeout)
        } catch is CancellationError {
            throw CancellationError()
        } catch {
            throw XQError.launchFailed(error.localizedDescription)
        }
        if result.timedOut { throw XQError.timedOut(command: name) }
        // A blocked builder and a missing registration both have a useful
        // structured doctor result, even though the command exits with 1.
        if case .doctor = command, result.exitCode == 1, !result.stdout.isEmpty { return result }
        // cleanApply distinguishes a refusal from a structured partial apply.
        if case .cleanApply = command { return result }
        guard result.exitCode == 0 else {
            throw XQError.commandFailed(
                command: name, exitCode: result.exitCode,
                stderr: result.stderrString.trimmingCharacters(in: .whitespacesAndNewlines))
        }
        return result
    }

    /// Check the version before decoding incompatible fields, without scanning
    /// a large JSON document a second time.
    private struct StatusResponse<Value: Decodable>: Decodable {
        let value: Value
        private struct Probe: Decodable { let schemaVersion: Int }

        init(from decoder: Decoder) throws {
            guard let probe = try? Probe(from: decoder) else {
                throw XQError.malformedOutput(command: "status", detail: "missing schema_version")
            }
            guard supportedStatusSchemaVersions.contains(probe.schemaVersion) else {
                throw XQError.unsupportedSchema(found: probe.schemaVersion)
            }
            value = try Value(from: decoder)
        }
    }

    private func decode<T: Decodable>(_ result: CommandResult, command: String) throws -> T {
        if result.truncated { throw XQError.malformedOutput(command: command, detail: "output exceeded the size limit") }
        do {
            return try XQDecoding.decoder().decode(T.self, from: result.stdout)
        } catch let error as XQError {
            throw error
        } catch {
            throw XQError.malformedOutput(command: command, detail: String(describing: error))
        }
    }
}
