import Foundation

/// An agent client the shared skill and hooks can be installed for. The raw
/// value is the `xq install` target.
public enum AgentClient: String, CaseIterable, Identifiable, Sendable {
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
        home: String = FileManager.default.homeDirectoryForCurrentUser.path,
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

/// Where `xq install` and `xq init` will act, derived from file presence only
/// (the GUI never runs git). The CLI stays authoritative.
public struct WorktreeScope: Equatable, Sendable {
    public enum Kind: Equatable, Sendable { case mainWorktree, linkedWorktree }
    public var selectedPath: String
    public var root: String
    public var kind: Kind

    /// True when the chosen folder is inside the worktree rather than its root.
    public var isSubfolder: Bool { selectedPath != root }

    public static func resolve(_ path: String, fileManager: FileManager = .default) -> WorktreeScope? {
        guard !path.isEmpty else { return nil }
        var url = URL(fileURLWithPath: path, isDirectory: true).standardizedFileURL
        while true {
            var isDirectory: ObjCBool = false
            let marker = url.appendingPathComponent(".git").path
            if fileManager.fileExists(atPath: marker, isDirectory: &isDirectory) {
                return WorktreeScope(
                    selectedPath: URL(fileURLWithPath: path).standardizedFileURL.path,
                    root: url.path, kind: isDirectory.boolValue ? .mainWorktree : .linkedWorktree)
            }
            let parent = url.deletingLastPathComponent()
            if parent.path == url.path { return nil }
            url = parent
        }
    }
}
