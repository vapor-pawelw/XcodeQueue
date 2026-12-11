import Foundation

/// `xq init` and `xq install`: explicit user-triggered setup commands. They
/// are separate from the queue controls in `XQCommand`.
public enum XQSetupCommand: Equatable, Sendable {
    case initialize(useMainWorktree: Bool)
    case install(AgentClient)

    /// The argv after the executable path. One install target per call; the
    /// GUI never passes `all`, so one client's conflict cannot hide another.
    public var arguments: [String] {
        switch self {
        case .initialize(let main): main ? ["init", "--use-main-worktree"] : ["init"]
        case .install(let client): ["install", client.installTarget]
        }
    }

    /// `xq init` may create a worktree, which takes longer than a status read.
    var timeout: TimeInterval {
        switch self {
        case .initialize: 120
        case .install: 30
        }
    }
}

extension XQClient {
    /// Runs `xq init`, the registration step. Throws on a nonzero exit.
    public func initialize(useMainWorktree: Bool = false) async throws -> CommandResult {
        let result = try await runSetup(.initialize(useMainWorktree: useMainWorktree))
        guard result.exitCode == 0 else {
            throw XQError.commandFailed(
                command: "init", exitCode: result.exitCode,
                stderr: result.stderrString.trimmingCharacters(in: .whitespacesAndNewlines))
        }
        return result
    }

    /// Runs `xq install <client>`. A conflict exits nonzero but still returns
    /// the partial report (the files that were installed); only an inability
    /// to run `xq` at all throws.
    public func install(_ client: AgentClient) async throws -> InstallOutcome {
        let result = try await runSetup(.install(client))
        return InstallOutcome.parse(
            client: client, exitCode: result.exitCode,
            stdout: result.stdoutString, stderr: result.stderrString)
    }

    private func runSetup(_ command: XQSetupCommand) async throws -> CommandResult {
        guard FileManager.default.isExecutableFile(atPath: executable.path) else {
            throw XQError.executableUnavailable(path: executable.path)
        }
        var isDirectory: ObjCBool = false
        guard FileManager.default.fileExists(atPath: repository.path, isDirectory: &isDirectory), isDirectory.boolValue else {
            throw XQError.repositoryUnavailable(path: repository.path)
        }
        let result: CommandResult
        do {
            result = try await runner.run(
                executable: executable, arguments: command.arguments,
                workingDirectory: repository, timeout: max(timeout, command.timeout))
        } catch {
            throw XQError.launchFailed(error.localizedDescription)
        }
        if result.timedOut { throw XQError.timedOut(command: command.arguments.first ?? "") }
        return result
    }
}

extension XQError {
    /// `xq` reported the repository has no registered builder yet.
    public var isUnregisteredRepository: Bool {
        guard case .commandFailed("status", 1, let stderr) = self else { return false }
        let message = stderr.trimmingCharacters(in: .whitespacesAndNewlines)
        let hint = ". Run xq init in this repository"
        // Other failures can mention xq init, including recovery instructions
        // for state files. Only an absent builder is routine first-time setup.
        return message == "builder is not registered" + hint
            || message == "xq status: builder is not registered" + hint
            || (message.hasPrefix("xq status: builder is not registered: \"") && message.hasSuffix("\"" + hint))
    }
}
