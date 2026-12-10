import Foundation

/// Where to find `xq` and which repository to control.
public struct GUISettings: Equatable, Sendable {
    public var cliPath: String
    public var repositoryPath: String

    public init(cliPath: String = "", repositoryPath: String = "") {
        self.cliPath = cliPath; self.repositoryPath = repositoryPath
    }

    public var isComplete: Bool { !cliPath.isEmpty && !repositoryPath.isEmpty }

    public static let cliEnvironmentKey = "XQ_CLI_PATH"
    public static let repositoryEnvironmentKey = "XQ_REPOSITORY"

    private static let cliDefaultsKey = "xq.cliPath"
    private static let repoDefaultsKey = "xq.repositoryPath"

    /// Precedence: launch arguments (`--xq-path P`, `--repo P`), environment
    /// (fixtures and tests inject the CLI this way), saved preferences, then the
    /// first conventional install location that exists.
    public static func resolve(
        arguments: [String] = CommandLine.arguments,
        environment: [String: String] = ProcessInfo.processInfo.environment,
        defaults: UserDefaults = .standard,
        fileManager: FileManager = .default
    ) -> GUISettings {
        func argument(_ name: String) -> String? {
            guard let i = arguments.firstIndex(of: name), i + 1 < arguments.count else { return nil }
            return arguments[i + 1]
        }
        var cli = argument("--xq-path") ?? environment[cliEnvironmentKey]
            ?? defaults.string(forKey: cliDefaultsKey) ?? ""
        let repo = argument("--repo") ?? environment[repositoryEnvironmentKey]
            ?? defaults.string(forKey: repoDefaultsKey) ?? ""
        if cli.isEmpty {
            let home = fileManager.homeDirectoryForCurrentUser.path
            cli = ["\(home)/.local/bin/xq", "/opt/homebrew/bin/xq", "/usr/local/bin/xq"]
                .first { fileManager.isExecutableFile(atPath: $0) } ?? ""
        }
        return GUISettings(cliPath: cli, repositoryPath: repo)
    }

    public func save(to defaults: UserDefaults = .standard) {
        defaults.set(cliPath, forKey: Self.cliDefaultsKey)
        defaults.set(repositoryPath, forKey: Self.repoDefaultsKey)
    }

    public func makeClient(runner: any CommandRunning = ProcessCommandRunner()) throws -> XQClient {
        guard isComplete else { throw XQError.notConfigured }
        return XQClient(
            executable: URL(fileURLWithPath: cliPath),
            repository: URL(fileURLWithPath: repositoryPath, isDirectory: true), runner: runner)
    }
}
