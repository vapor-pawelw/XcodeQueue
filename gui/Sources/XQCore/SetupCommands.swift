import Foundation

/// Only these modes can be requested. A future mode read from status must
/// never fall back to a plain `init`.
public enum BuilderChoice: Hashable, Sendable {
    case dedicated, pool, mainWorktree

    var mode: BuilderMode {
        switch self {
        case .dedicated: .dedicated
        case .pool: .pool
        case .mainWorktree: .mainWorktree
        }
    }
}

/// Creating a pool and upgrading a queue have distinct preconditions. There
/// is deliberately no command for an unconditional pool request.
public enum BuilderInitialization: Equatable, Sendable {
    case create(BuilderChoice)
    case upgradeToPool

    var choice: BuilderChoice {
        switch self {
        case .create(let choice): choice
        case .upgradeToPool: .pool
        }
    }
}

/// `xq init` and `xq install`: explicit user-triggered setup commands. They
/// are separate from the queue controls in `XQCommand`.
public enum XQSetupCommand: Equatable, Sendable {
    case initialize(BuilderInitialization)
    case install(AgentClient, scope: AgentInstallScope = .worktree)
    case migrate(AgentClient, token: String)

    /// The argv after the executable path. One install target per call; the
    /// GUI never passes `all`, so one client's conflict cannot hide another.
    public var arguments: [String] {
        switch self {
        case .initialize(.create(.dedicated)): ["init"]
        case .initialize(.create(.pool)): ["init", "--builder-pool", "--if-unregistered"]
        case .initialize(.create(.mainWorktree)): ["init", "--use-main-worktree"]
        case .initialize(.upgradeToPool): ["init", "--builder-pool", "--if-paused-single"]
        case .install(let client, .worktree): ["install", client.installTarget]
        case .install(let client, .account): ["install", client.installTarget, "--global"]
        case .migrate(let client, let token): ["install", client.installTarget, "--global", "--migrate-worktree", token]
        }
    }

    /// `xq init` may create a worktree, which takes longer than a status read.
    var timeout: TimeInterval {
        switch self {
        case .initialize: 120
        case .install, .migrate: 30
        }
    }
}

extension XQClient {
    /// Runs `xq init`, the registration step. Throws on a nonzero exit.
    public func initialize(_ initialization: BuilderInitialization = .create(.dedicated)) async throws -> CommandResult {
        let result = try await runSetup(.initialize(initialization))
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
    public func install(_ client: AgentClient, scope: AgentInstallScope = .worktree) async throws -> InstallOutcome {
        let result = try await runSetup(.install(client, scope: scope))
        return InstallOutcome.parse(
            client: client, scope: scope, exitCode: result.exitCode,
            stdout: result.stdoutString, stderr: result.stderrString)
    }

    func migrate(_ client: AgentClient, token: String) async throws -> InstallOutcome {
        let command = XQSetupCommand.migrate(client, token: token)
        let result = try await runSetup(command)
        var outcome = InstallOutcome.parse(client: client, scope: .account, exitCode: result.exitCode,
                                           stdout: result.stdoutString, stderr: result.stderrString)
        outcome.arguments = command.arguments
        return outcome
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
