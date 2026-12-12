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
    /// An `xq` that an earlier version saved automatically and this one set
    /// aside for the bundled copy. Offered in Settings as a deliberate switch.
    public var previousCLIPath: String?

    public init(
        cliPath: String = "", repositoryPath: String = "",
        cliSource: CLISource = .custom, cliNotice: String? = nil, previousCLIPath: String? = nil
    ) {
        self.cliPath = cliPath; self.repositoryPath = repositoryPath
        self.cliSource = cliSource; self.cliNotice = cliNotice; self.previousCLIPath = previousCLIPath
    }

    public var isComplete: Bool { !cliPath.isEmpty && !repositoryPath.isEmpty }

    public static let cliEnvironmentKey = "XQ_CLI_PATH"
    public static let repositoryEnvironmentKey = "XQ_REPOSITORY"

    private static let cliDefaultsKey = "xq.cliPath"
    /// Set alongside `xq.cliPath` when the path was chosen explicitly. Versions
    /// before the bundled copy saved whatever executable they had found, so a
    /// path without this mark may never have been the user's choice.
    private static let cliChosenDefaultsKey = "xq.cliPathChosen"
    private static let repoDefaultsKey = "xq.repositoryPath"

    /// Where versions without a bundled copy looked for `xq` and then saved it.
    public static func conventionalLocations(home: String = UserHome.path()) -> [String] {
        ["\(home)/.local/bin/xq", "/opt/homebrew/bin/xq", "/usr/local/bin/xq"]
    }

    private static func argument(_ name: String, in arguments: [String]) -> String? {
        guard let i = arguments.firstIndex(of: name), i + 1 < arguments.count else { return nil }
        return arguments[i + 1]
    }

    private static func launchRepository(_ arguments: [String], _ environment: [String: String]) -> String? {
        argument("--repo", in: arguments) ?? environment[repositoryEnvironmentKey]
    }

    /// Precedence for the executable: launch argument (`--xq-path P`), environment
    /// (fixtures and tests inject the CLI this way), a saved custom path that
    /// still exists, the copy bundled in the app, then the first conventional
    /// install location. A saved path that has disappeared falls back to the next
    /// choice and says so in `cliNotice`; it is not deleted, so it works again if
    /// it reappears, and is dropped when settings are saved. A conventional
    /// location that an earlier version saved by itself (no explicit-choice mark)
    /// gives way to the bundled copy, with a notice and `previousCLIPath` so the
    /// user can switch back deliberately; any other saved path is kept as an
    /// explicit choice. The repository comes from `--repo`, `XQ_REPOSITORY` or
    /// saved preferences.
    public static func resolve(
        arguments: [String] = CommandLine.arguments,
        environment: [String: String] = ProcessInfo.processInfo.environment,
        defaults: UserDefaults = .standard,
        fileManager: FileManager = .default,
        bundled: URL? = BundledCLI.locate()
    ) -> GUISettings {
        let path = launchRepository(arguments, environment)
            ?? defaults.string(forKey: repoDefaultsKey) ?? ""
        // Resolve Finder aliases saved by earlier versions without rewriting preferences.
        let repo = repositoryDirectory(path) ?? path
        if let override = argument("--xq-path", in: arguments) ?? environment[cliEnvironmentKey], !override.isEmpty {
            return GUISettings(cliPath: override, repositoryPath: repo, cliSource: .launchOverride)
        }
        var settings = defaultCLI(repositoryPath: repo, bundled: bundled, fileManager: fileManager)
        if let saved = defaults.string(forKey: cliDefaultsKey), !saved.isEmpty {
            let chosen = defaults.bool(forKey: cliChosenDefaultsKey)
            let home = UserHome.path(environment: environment, fileManager: fileManager)
            if ExecutableLocator.fileIsExecutable(saved), !chosen, settings.cliSource == .bundled,
               conventionalLocations(home: home).contains(saved) {
                settings.previousCLIPath = saved
                settings.cliNotice = "Earlier versions of XcodeQueue picked the xq at \(saved) automatically. This version uses the xq bundled with the app. To keep using the other one, choose it below."
            } else if ExecutableLocator.fileIsExecutable(saved) {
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
        cliPath = path; cliSource = .custom; cliNotice = nil; previousCLIPath = nil
    }

    /// Goes back to the bundled copy (or the conventional fallback during development).
    public mutating func useDefaultCLI(bundled: URL? = BundledCLI.locate()) {
        let fresh = Self.defaultCLI(repositoryPath: repositoryPath, bundled: bundled)
        cliPath = fresh.cliPath; cliSource = fresh.cliSource; cliNotice = nil; previousCLIPath = nil
    }

    /// Saves the repository and, only when one was chosen explicitly, the custom
    /// executable, marked as chosen. The bundled path is never saved because it
    /// follows the app. An earlier version's automatic choice that was set aside
    /// is kept, unmarked, until the user picks an executable, so the switch back
    /// stays offered.
    /// Opening a folder only changes the repository. In particular it must not
    /// accept a fallback for a temporarily unavailable custom executable.
    /// Apply the returned settings so xq runs in the same folder shown in Open Recent.
    @discardableResult
    public func save(
        to defaults: UserDefaults = .standard, repositoryOnly: Bool = false,
        replacing current: GUISettings? = nil,
        arguments: [String] = CommandLine.arguments,
        environment: [String: String] = ProcessInfo.processInfo.environment
    ) -> GUISettings {
        let directory = repositoryDirectory(repositoryPath)
        var effective = self
        effective.repositoryPath = directory ?? repositoryPath
        let previous = defaults.string(forKey: Self.repoDefaultsKey)
        // Compare a draft with the queue it replaces. The launch override is
        // only the starting point and can be explicitly selected again later.
        let original = current?.repositoryPath ?? Self.launchRepository(arguments, environment) ?? previous ?? ""
        if repositoryOnly || effective.repositoryPath != (repositoryDirectory(original) ?? original) {
            if let directory { RecentRepository.remember(directory, previous: previous, in: defaults) }
            if effective.repositoryPath != previous { defaults.set(effective.repositoryPath, forKey: Self.repoDefaultsKey) }
        }
        guard !repositoryOnly else { return effective }
        switch cliSource {
        case .custom:
            defaults.set(cliPath, forKey: Self.cliDefaultsKey)
            defaults.set(true, forKey: Self.cliChosenDefaultsKey)
        case .launchOverride: break
        case .bundled, .conventional, .none:
            if let previousCLIPath {
                defaults.set(previousCLIPath, forKey: Self.cliDefaultsKey)
                defaults.removeObject(forKey: Self.cliChosenDefaultsKey)
            } else {
                defaults.removeObject(forKey: Self.cliDefaultsKey)
                defaults.removeObject(forKey: Self.cliChosenDefaultsKey)
            }
        }
        return effective
    }

    public func makeClient(runner: any CommandRunning = ProcessCommandRunner()) throws -> XQClient {
        // The executable first: a broken or missing xq must not look like routine setup.
        guard !cliPath.isEmpty else { throw XQError.executableUnavailable(path: "") }
        guard !repositoryPath.isEmpty else { throw XQError.notConfigured }
        return XQClient(
            executable: URL(fileURLWithPath: cliPath, isDirectory: false),
            repository: URL(fileURLWithPath: repositoryPath, isDirectory: true), runner: runner)
    }
}
