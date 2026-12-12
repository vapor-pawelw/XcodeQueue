import Foundation

/// Every operation the GUI can ask of the CLI. The GUI reads and controls queue
/// state only through these commands.
public enum XQCommand: Equatable, Sendable {
    case status
    case jobStatus(String)
    case logs(String, tail: Int)
    case cancel(String)
    case pause(abort: Bool)
    case pauseIfActive(String)
    case resume
    case cleanPreview
    case cleanApply(ifPreview: String)

    /// The argv after the executable path.
    public var arguments: [String] {
        switch self {
        case .status: ["status", "--json"]
        case .jobStatus(let id): ["status", id, "--json"]
        case .logs(let id, let tail): ["logs", id, "--tail", String(tail)]
        case .cancel(let id): ["cancel", id]
        case .pause(let abort): abort ? ["pause", "--abort"] : ["pause"]
        case .pauseIfActive(let id): ["pause", "--abort", "--if-active", id]
        case .resume: ["resume"]
        case .cleanPreview: ["clean", "--json"]
        case .cleanApply(let token): ["clean", "--apply", "--if-preview", token, "--json"]
        }
    }

    var jobID: String? {
        switch self {
        case .jobStatus(let id), .logs(let id, _), .cancel(let id), .pauseIfActive(let id): id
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
        let result = try await execute(.status)
        try checkSchema(result)
        let status: QueueStatus = try decode(result, command: "status")
        if status.schemaVersion == 2, status.builder.mode != .pool || status.builders?.count != 2 {
            throw XQError.malformedOutput(command: "status", detail: "missing builder pool status")
        }
        return status
    }

    public func jobStatus(_ id: String) async throws -> Job {
        let result = try await execute(.jobStatus(id))
        try checkSchema(result)
        let single: SingleJobStatus = try decode(result, command: "status")
        return single.job
    }

    /// Bounded tail of captured output as plain text.
    public func logs(_ id: String, tail: Int = 200) async throws -> String {
        try await execute(.logs(id, tail: tail)).stdoutString
    }

    public func cancel(_ id: String) async throws { _ = try await execute(.cancel(id)) }
    public func pause(abort: Bool = false) async throws { _ = try await execute(.pause(abort: abort)) }
    public func pauseIfActive(_ id: String) async throws { _ = try await execute(.pauseIfActive(id)) }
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
        let name = command.arguments.prefix { !$0.hasPrefix("-") }.joined(separator: " ")
        let result: CommandResult
        do {
            result = try await runner.run(
                executable: executable, arguments: command.arguments,
                workingDirectory: repository, timeout: timeout)
        } catch {
            throw XQError.launchFailed(error.localizedDescription)
        }
        if result.timedOut { throw XQError.timedOut(command: name) }
        // cleanApply distinguishes a refusal from a structured partial apply.
        if case .cleanApply = command { return result }
        guard result.exitCode == 0 else {
            throw XQError.commandFailed(
                command: name, exitCode: result.exitCode,
                stderr: result.stderrString.trimmingCharacters(in: .whitespacesAndNewlines))
        }
        return result
    }

    /// Read only the version first so a newer, incompatible payload reports an
    /// upgrade message instead of a decoding error.
    private func checkSchema(_ result: CommandResult) throws {
        struct Probe: Decodable { var schemaVersion: Int }
        guard let probe = try? XQDecoding.decoder().decode(Probe.self, from: result.stdout) else {
            throw XQError.malformedOutput(command: "status", detail: "missing schema_version")
        }
        guard supportedStatusSchemaVersions.contains(probe.schemaVersion) else {
            throw XQError.unsupportedSchema(found: probe.schemaVersion)
        }
    }

    private func decode<T: Decodable>(_ result: CommandResult, command: String) throws -> T {
        if result.truncated { throw XQError.malformedOutput(command: command, detail: "output exceeded the size limit") }
        do {
            return try XQDecoding.decoder().decode(T.self, from: result.stdout)
        } catch {
            throw XQError.malformedOutput(command: command, detail: String(describing: error))
        }
    }
}
