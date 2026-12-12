import Darwin
import Foundation

/// An agent client the shared skill and hooks can be installed for. The raw
/// value is the `xq install` target.
public enum AgentClient: String, CaseIterable, Decodable, Identifiable, Sendable {
    case claude, codex, opencode

    public var id: String { rawValue }
    public var installTarget: String { rawValue }

    public var displayName: String {
        switch self {
        case .claude: "Claude Code"
        case .codex: "Codex CLI"
        case .opencode: "OpenCode"
        }
    }

    /// Executable file names looked up on disk. Never run.
    var executableNames: [String] { [rawValue] }

    static func localIntegrations(at worktree: String?) -> Set<AgentClient> {
        guard let worktree else { return [] }
        let files: [AgentClient: [String]] = [
            .codex: [".agents/skills/xcodequeue/SKILL.md", ".codex/hooks/xcodequeue-pre-command.py"],
            .claude: [".claude/skills/xcodequeue/SKILL.md", ".claude/hooks/xcodequeue-pre-command.sh"],
            .opencode: [".opencode/skills/xcodequeue/SKILL.md", ".opencode/plugins/xcodequeue.js"],
        ]
        return Set(files.compactMap { client, names in
            names.contains { FileManager.default.fileExists(atPath: worktree + "/" + $0) } ? client : nil
        })
    }

    /// Show a single, passive prompt on opening a queue. Only the CLI's
    /// inspection in Set Up can authorize a migration of these files.
    public static func worktreeClients(at path: String) async -> [AgentClient] {
        await Task.detached {
            let files = localIntegrations(at: WorktreeScope.resolve(path)?.root)
            return allCases.filter(files.contains)
        }.value
    }

    /// Locations beyond PATH where each client's installer or package manager
    /// commonly places it, relative to the home folder.
    var conventionalHomeDirectories: [String] {
        switch self {
        case .claude: [".local/bin", ".claude/local", ".npm-global/bin", ".volta/bin", ".bun/bin"]
        case .codex: [".local/bin", ".npm-global/bin", ".volta/bin", ".bun/bin"]
        case .opencode: [".opencode/bin", ".local/bin", ".npm-global/bin", ".volta/bin", ".bun/bin"]
        }
    }
}

public enum AgentInstallScope: String, CaseIterable, Sendable {
    case account, worktree

    public var title: String {
        switch self {
        case .account: "My account"
        case .worktree: "This worktree"
        }
    }

    public var explanation: String {
        switch self {
        case .account: "One install for all worktrees. Only repositories with a queue use it."
        case .worktree: "Adds files to this checkout. Other worktrees may need a separate install."
        }
    }
}

public struct AgentSelection: Equatable, Sendable {
    public let scope: AgentInstallScope
    public let clients: Set<AgentClient>
    public let migrations: [AgentClient: String]
}

public struct WorktreeAgentFiles: Decodable, Equatable, Sendable {
    public let paths: [String]?
    public let config: String?
    public let detail: String?
    let previewToken: String?

    var canMigrate: Bool {
        guard detail == nil, paths?.isEmpty == false || config != nil,
              let previewToken, previewToken.utf8.count == 64 else { return false }
        return previewToken.utf8.allSatisfy { (48...57).contains($0) || (97...102).contains($0) }
    }
}

/// File presence is separate from the client's runtime trust decision.
public struct AgentFiles: Decodable, Equatable, Sendable {
    public enum State: String, Decodable, Sendable { case installed, missing, update, conflict, unavailable }
    public let target: AgentClient
    public let state: State
    public let paths: [String]?
    public let detail: String?
    public fileprivate(set) var worktree: WorktreeAgentFiles?
}

struct AgentFileReport: Decodable, Sendable {
    let schemaVersion: Int
    let helper: String
    let worktreeRoot: String?
    private(set) var clients: [AgentFiles]

    mutating func clearWorktree() {
        for index in clients.indices { clients[index].worktree = nil }
    }

    mutating func markInstalled(_ client: AgentClient, migrated: Bool) {
        guard let index = clients.firstIndex(where: { $0.target == client }) else { return }
        clients[index] = AgentFiles(target: client, state: .installed, paths: clients[index].paths,
                                    detail: nil, worktree: migrated ? nil : clients[index].worktree)
    }

    /// Older CLIs only support account inspection. Keep their response useful
    /// for the ordinary install flow, without ever inventing migration tokens.
    static func inspect(executable: String, home: String, root: String?, local: Set<AgentClient>,
                        runner: any CommandRunning) async -> Self? {
        let binary = URL(fileURLWithPath: executable, isDirectory: false)
        func read(in directory: String, worktree: Bool) async -> Self? {
            guard !Task.isCancelled,
                  let result = try? await runner.run(
                      executable: binary, arguments: worktree ? ["agents", "--worktree", "--json"] : ["agents", "--json"],
                      workingDirectory: URL(fileURLWithPath: directory, isDirectory: true), timeout: 5)
            else { return nil }
            return try? decode(result)
        }
        if let root, !local.isEmpty || ["/.claude/settings.json", "/.codex/hooks.json"].contains(where: {
            FileManager.default.fileExists(atPath: root + $0)
        }), let files = await read(in: root, worktree: true), let reported = files.worktreeRoot,
           URL(fileURLWithPath: reported, isDirectory: true).standardizedFileURL.path == root {
            return files
        }
        var files = await read(in: home, worktree: false)
        files?.clearWorktree()
        return files
    }

    static func decode(_ result: CommandResult) throws -> Self {
        let decoder = JSONDecoder()
        decoder.keyDecodingStrategy = .convertFromSnakeCase
        guard result.exitCode == 0, !result.timedOut, !result.truncated,
              let report = try? decoder.decode(Self.self, from: result.stdout),
              report.schemaVersion == 1, report.clients.count == AgentClient.allCases.count,
              Set(report.clients.map(\.target)) == Set(AgentClient.allCases) else {
            throw XQError.malformedOutput(command: "agents", detail: "Could not check account integrations.")
        }
        return report
    }
}

/// Locates executables by file presence only. Nothing found is launched, and no
/// shell is involved, so a hostile or broken candidate cannot run from here.
public struct ExecutableLocator: Sendable {
    public struct Match: Equatable, Sendable {
        public enum Source: Equatable, Sendable { case path, conventional }
        public var path: String
        public var source: Source
    }

    public var environment: [String: String]
    public var home: String
    public var isExecutable: @Sendable (String) -> Bool

    public static let systemDirectories = ["/opt/homebrew/bin", "/usr/local/bin", "/usr/bin"]

    public init(
        environment: [String: String] = ProcessInfo.processInfo.environment,
        home: String = UserHome.path(),
        isExecutable: @escaping @Sendable (String) -> Bool = ExecutableLocator.fileIsExecutable
    ) {
        self.environment = environment; self.home = home; self.isExecutable = isExecutable
    }

    public static func fileIsExecutable(_ path: String) -> Bool {
        var isDirectory: ObjCBool = false
        return FileManager.default.fileExists(atPath: path, isDirectory: &isDirectory)
            && !isDirectory.boolValue && FileManager.default.isExecutableFile(atPath: path)
    }

    /// Absolute PATH entries only. A relative entry would resolve against
    /// whatever directory the app happens to run in.
    public var pathDirectories: [String] {
        (environment["PATH"] ?? "").split(separator: ":").map(String.init).filter { $0.hasPrefix("/") }
    }

    public func find(_ names: [String], homeDirectories: [String]) -> Match? {
        var seen = Set<String>()
        let candidates: [(String, Match.Source)] =
            pathDirectories.map { ($0, .path) }
            + homeDirectories.map { ("\(home)/\($0)", .conventional) }
            + Self.systemDirectories.map { ($0, .conventional) }
        for (directory, source) in candidates where seen.insert(directory).inserted {
            for name in names {
                let path = "\(directory)/\(name)"
                if isExecutable(path) { return Match(path: path, source: source) }
            }
        }
        return nil
    }

    public func findXQ() -> Match? { find(["xq"], homeDirectories: [".local/bin"]) }

    public func detectClients() -> [DetectedClient] {
        AgentClient.allCases.compactMap { client in
            find(client.executableNames, homeDirectories: client.conventionalHomeDirectories)
                .map { DetectedClient(client: client, path: $0.path, source: $0.source) }
        }
    }
}

/// Availability is a suggestion only. A client on disk says nothing about
/// whether its hooks are enabled or trusted.
public struct DetectedClient: Equatable, Identifiable, Sendable {
    public var client: AgentClient
    public var path: String
    public var source: ExecutableLocator.Match.Source
    public var id: String { client.id }
}

/// Setup estimates where `xq install` and `xq init` will act from local markers.
/// Queue dispatch separately verifies Git's root and common directory.
public struct WorktreeScope: Equatable, Sendable {
    public enum Kind: Equatable, Sendable { case mainWorktree, linkedWorktree }
    public var selectedPath: String
    public var root: String
    public var kind: Kind

    /// True when the chosen folder is inside the worktree rather than its root.
    public var isSubfolder: Bool { selectedPath != root }

    public static func resolve(_ path: String, fileManager: FileManager = .default) -> WorktreeScope? {
        // Resolve links and ".." in filesystem order, as Git does after chdir.
        // Constructing a relative file URL first can collapse "link/.." to ".".
        guard !path.isEmpty, !path.utf8.contains(0), let physical = realpath(path, nil) else { return nil }
        defer { free(physical) }
        let resolved = fileManager.string(withFileSystemRepresentation: physical, length: strlen(physical))
        var directory: ObjCBool = false
        guard fileManager.fileExists(atPath: resolved, isDirectory: &directory), directory.boolValue else { return nil }
        // Keep the system's preferred spelling for /var and /tmp in settings.
        let selected = URL(fileURLWithPath: resolved, isDirectory: true).standardizedFileURL
        var url = selected
        while true {
            var isDirectory: ObjCBool = false
            let marker = url.appendingPathComponent(".git").path
            if fileManager.fileExists(atPath: marker, isDirectory: &isDirectory) {
                return WorktreeScope(
                    selectedPath: selected.path,
                    root: url.path, kind: isDirectory.boolValue ? .mainWorktree : .linkedWorktree)
            }
            let parent = url.deletingLastPathComponent()
            if parent.path == url.path { return nil }
            url = parent
        }
    }
}

/// A path alone cannot distinguish a reviewed worktree from a new checkout
/// moved into the same location. Only setup needs to retain these identities.
struct SetupWorktree: Equatable, Sendable {
    let scope: WorktreeScope
    private let root: Identity
    private let marker: Identity

    private struct Identity: Equatable, Sendable {
        let device: UInt64
        let inode: UInt64
        let modified: Date?

        init?(_ url: URL) {
            guard let attributes = try? FileManager.default.attributesOfItem(atPath: url.path),
                  let device = attributes[.systemNumber] as? NSNumber,
                  let inode = attributes[.systemFileNumber] as? NSNumber else { return nil }
            self.device = device.uint64Value
            self.inode = inode.uint64Value
            // A linked worktree's .git file can be edited in place. Directory
            // timestamps, in contrast, change during ordinary Git operations.
            modified = attributes[.type] as? FileAttributeType == .typeRegular
                ? attributes[.modificationDate] as? Date : nil
        }
    }

    init?(_ path: String) {
        guard let scope = WorktreeScope.resolve(path) else { return nil }
        let url = URL(fileURLWithPath: scope.root, isDirectory: true)
        guard let root = Identity(url),
              let marker = Identity(url.appendingPathComponent(".git").resolvingSymlinksInPath()) else { return nil }
        self.scope = scope
        self.root = root
        self.marker = marker
    }
}
