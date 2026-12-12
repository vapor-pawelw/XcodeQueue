import Foundation

/// One `xq install <client>` run. Raw output is always kept: the parsed fields
/// are a convenience over what the CLI printed, never a replacement for it.
public struct InstallOutcome: Equatable, Sendable {
    public enum State: Equatable, Sendable {
        case succeeded
        /// Nonzero exit with at least one reported conflict. Partial stdout is kept.
        case conflict
        case failed
        /// xq could not be run at all (missing binary or folder, timeout).
        case notRun(String)
    }

    public struct Conflict: Equatable, Sendable {
        public var path: String
        public var reason: String
        public var resolution: String
    }

    public var client: AgentClient
    public var arguments: [String]
    public var exitCode: Int32?
    public var stdout: String
    public var stderr: String
    public var state: State
    public var changed: [String]
    public var unchanged: [String]
    public var conflicts: [Conflict]
    /// Instructions the client needs before hooks take effect.
    public var trustSteps: [String]
    /// The CLI withheld trust guidance until conflicts are fixed.
    public var trustDeferred: Bool
    public var repositoryInstructions: String?

    public var isSuccess: Bool { state == .succeeded }
    public var isMigration: Bool { arguments.contains("--migrate-worktree") }
    public var backupPath: String? {
        guard isMigration, let line = stdout.split(separator: "\n").first(where: { $0.hasPrefix("Backup ") }) else { return nil }
        return String(line.dropFirst("Backup ".count))
    }
    public var changedNothing: Bool { isSuccess && changed.isEmpty && !isMigration }

    public static func notRun(_ client: AgentClient, scope: AgentInstallScope = .worktree, message: String) -> InstallOutcome {
        InstallOutcome(
            client: client, arguments: XQSetupCommand.install(client, scope: scope).arguments, exitCode: nil, stdout: "",
            stderr: message, state: .notRun(message), changed: [], unchanged: [], conflicts: [],
            trustSteps: [], trustDeferred: false, repositoryInstructions: nil)
    }

    public static func parse(client: AgentClient, scope: AgentInstallScope = .worktree, exitCode: Int32, stdout: String, stderr: String) -> InstallOutcome {
        var changed: [String] = [], unchanged: [String] = [], trust: [String] = []
        var deferred = false
        var template: [Substring] = []
        var inTemplate = false
        for line in stdout.split(separator: "\n", omittingEmptySubsequences: false) {
            if inTemplate { template.append(line); continue }
            if line.hasPrefix("Installed ") { changed.append(String(line.dropFirst("Installed ".count))) }
            else if line.hasPrefix("Unchanged ") { unchanged.append(String(line.dropFirst("Unchanged ".count))) }
            else if line.hasPrefix("Resolve the reported issues") { deferred = true }
            else if line.hasPrefix("Optional template to add") { inTemplate = true }
            else if let step = trustStep(String(line)) { trust.append(step) }
        }
        let conflicts = parseConflicts(stderr)
        let instructions = template.joined(separator: "\n").trimmingCharacters(in: .whitespacesAndNewlines)
        let state: State = exitCode == 0 ? .succeeded : (conflicts.isEmpty ? .failed : .conflict)
        return InstallOutcome(
            client: client, arguments: XQSetupCommand.install(client, scope: scope).arguments, exitCode: exitCode,
            stdout: stdout, stderr: stderr, state: state, changed: changed, unchanged: unchanged,
            conflicts: conflicts, trustSteps: trust, trustDeferred: deferred,
            repositoryInstructions: instructions.isEmpty ? nil : instructions)
    }

    /// `claude: Review ...` -> the instruction, for a known target prefix.
    private static func trustStep(_ line: String) -> String? {
        for client in AgentClient.allCases where line.hasPrefix("\(client.installTarget): ") {
            return line
        }
        return nil
    }

    /// `xq install: conflict at "PATH": REASON` followed by resolution lines.
    private static func parseConflicts(_ stderr: String) -> [Conflict] {
        let marker = "xq install: conflict at \""
        var result: [Conflict] = []
        var resolution: [String] = []
        func closeCurrent() {
            guard !result.isEmpty else { return }
            result[result.count - 1].resolution = resolution.joined(separator: "\n")
                .trimmingCharacters(in: .whitespacesAndNewlines)
            resolution = []
        }
        for line in stderr.split(separator: "\n", omittingEmptySubsequences: false) {
            if line.hasPrefix(marker) {
                closeCurrent()
                let rest = line.dropFirst(marker.count)
                if let end = rest.range(of: "\": ") {
                    result.append(Conflict(path: String(rest[..<end.lowerBound]),
                                           reason: String(rest[end.upperBound...]), resolution: ""))
                } else {
                    result.append(Conflict(path: String(rest.dropLast(rest.hasSuffix("\"") ? 1 : 0)), reason: "", resolution: ""))
                }
            } else if !result.isEmpty {
                resolution.append(String(line))
            }
        }
        closeCurrent()
        return result
    }
}
