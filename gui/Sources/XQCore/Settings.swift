import Foundation

/// The user's home folder, taken from `HOME` like `xq` itself so both always agree
/// (and so a disposable `HOME` keeps every write inside it), falling back to the
/// account's home folder.
public enum UserHome {
    public static func path(
        environment: [String: String] = ProcessInfo.processInfo.environment,
        fileManager: FileManager = .default
    ) -> String {
        if let home = environment["HOME"], home.hasPrefix("/") { return home }
        return fileManager.homeDirectoryForCurrentUser.path
    }
}

/// The `xq` copy packaged inside the app. The location is derived from the app
/// bundle each time it is asked for, never saved, so moving or renaming the app
/// keeps working.
public enum BundledCLI {
    /// Path of the helper inside the app, relative to the bundle root.
    public static let relativePath = "Contents/Helpers/xq"

    public static func locate(
        bundleURL: URL = Bundle.main.bundleURL, fileManager: FileManager = .default
    ) -> URL? {
        let candidate = bundleURL.appendingPathComponent(relativePath)
        return ExecutableLocator.fileIsExecutable(candidate.path) ? candidate : nil
    }
}

/// Where the effective `xq` came from. Only `.custom` is ever saved.
public enum CLISource: Equatable, Sendable {
    /// `--xq-path` or `XQ_CLI_PATH`: development and test injection.
    case launchOverride
    /// Chosen explicitly in Advanced settings.
    case custom
    /// The copy packaged in the app. The default.
    case bundled
    /// A conventional install location, used only when the app has no bundled copy
    /// (running the bare executable during development).
    case conventional
    case none
}

/// Where to find `xq` and which repository to control.
public struct GUISettings: Equatable, Sendable {
    /// The executable the GUI runs. Resolved on every launch.
    public var cliPath: String
    public var repositoryPath: String
    public var cliSource: CLISource
    /// Explains a fallback, such as a saved custom path that no longer exists.
    public var cliNotice: String?

    public init(
        cliPath: String = "", repositoryPath: String = "",
        cliSource: CLISource = .custom, cliNotice: String? = nil
    ) {
        self.cliPath = cliPath; self.repositoryPath = repositoryPath
        self.cliSource = cliSource; self.cliNotice = cliNotice
    }

    public var isComplete: Bool { !cliPath.isEmpty && !repositoryPath.isEmpty }

    public static let cliEnvironmentKey = "XQ_CLI_PATH"
    public static let repositoryEnvironmentKey = "XQ_REPOSITORY"

    private static let cliDefaultsKey = "xq.cliPath"
    private static let repoDefaultsKey = "xq.repositoryPath"

    /// Precedence for the executable: launch argument (`--xq-path P`), environment
    /// (fixtures and tests inject the CLI this way), a saved custom path that
    /// still exists, the copy bundled in the app, then the first conventional
    /// install location. A saved path that has disappeared falls back to the next
    /// choice and says so in `cliNotice`; it is not deleted, so it works again if
    /// it reappears, and is dropped when settings are saved. The repository comes
    /// from `--repo`, `XQ_REPOSITORY` or saved preferences.
    public static func resolve(
        arguments: [String] = CommandLine.arguments,
        environment: [String: String] = ProcessInfo.processInfo.environment,
        defaults: UserDefaults = .standard,
        fileManager: FileManager = .default,
        bundled: URL? = BundledCLI.locate()
    ) -> GUISettings {
        func argument(_ name: String) -> String? {
            guard let i = arguments.firstIndex(of: name), i + 1 < arguments.count else { return nil }
            return arguments[i + 1]
        }
        let repo = argument("--repo") ?? environment[repositoryEnvironmentKey]
            ?? defaults.string(forKey: repoDefaultsKey) ?? ""
        if let override = argument("--xq-path") ?? environment[cliEnvironmentKey], !override.isEmpty {
            return GUISettings(cliPath: override, repositoryPath: repo, cliSource: .launchOverride)
        }
        var settings = defaultCLI(repositoryPath: repo, bundled: bundled, fileManager: fileManager)
        if let saved = defaults.string(forKey: cliDefaultsKey), !saved.isEmpty {
            if ExecutableLocator.fileIsExecutable(saved) {
                settings.cliPath = saved
                settings.cliSource = .custom
            } else {
                let fallback = settings.cliSource == .bundled
                    ? "the xq bundled with the app" : "the default xq"
                settings.cliNotice = "The saved xq at \(saved) is missing or not executable, so XcodeQueue is using \(fallback). Save settings to forget the old path."
            }
        }
        return settings
    }

    /// The executable used when nothing was chosen.
    public static func defaultCLI(
        repositoryPath: String = "", bundled: URL? = BundledCLI.locate(),
        fileManager: FileManager = .default
    ) -> GUISettings {
        if let bundled {
            return GUISettings(cliPath: bundled.path, repositoryPath: repositoryPath, cliSource: .bundled)
        }
        let home = UserHome.path(fileManager: fileManager)
        let found = ["\(home)/.local/bin/xq", "/opt/homebrew/bin/xq", "/usr/local/bin/xq"]
            .first { fileManager.isExecutableFile(atPath: $0) }
        return GUISettings(
            cliPath: found ?? "", repositoryPath: repositoryPath,
            cliSource: found == nil ? CLISource.none : .conventional)
    }

    /// Chooses an executable explicitly (Advanced).
    public mutating func useCustomCLI(_ path: String, bundled: URL? = BundledCLI.locate()) {
        guard !path.isEmpty else { useDefaultCLI(bundled: bundled); return }
        cliPath = path; cliSource = .custom; cliNotice = nil
    }

    /// Goes back to the bundled copy (or the conventional fallback during development).
    public mutating func useDefaultCLI(bundled: URL? = BundledCLI.locate()) {
        let fresh = Self.defaultCLI(repositoryPath: repositoryPath, bundled: bundled)
        cliPath = fresh.cliPath; cliSource = fresh.cliSource; cliNotice = nil
    }

    /// Saves the repository and, only when one was chosen explicitly, the custom
    /// executable. The bundled path is never saved because it follows the app.
    public func save(to defaults: UserDefaults = .standard) {
        defaults.set(repositoryPath, forKey: Self.repoDefaultsKey)
        switch cliSource {
        case .custom: defaults.set(cliPath, forKey: Self.cliDefaultsKey)
        case .launchOverride: break
        case .bundled, .conventional, .none: defaults.removeObject(forKey: Self.cliDefaultsKey)
        }
    }

    public func makeClient(runner: any CommandRunning = ProcessCommandRunner()) throws -> XQClient {
        guard isComplete else { throw XQError.notConfigured }
        return XQClient(
            executable: URL(fileURLWithPath: cliPath),
            repository: URL(fileURLWithPath: repositoryPath, isDirectory: true), runner: runner)
    }
}
