import CryptoKit
import Darwin
import Foundation

/// Shells whose startup files XcodeQueue knows how to edit.
public enum ShellKind: Equatable, Sendable {
    case zsh, bash
    case unsupported(String)

    public static func detect(shellPath: String) -> ShellKind {
        let name = URL(fileURLWithPath: shellPath).lastPathComponent
        switch name {
        case "zsh": return .zsh
        case "bash": return .bash
        default: return .unsupported(name.isEmpty ? "unknown" : name)
        }
    }

    /// The user's login shell: the account's registered shell first, since that
    /// is what Terminal starts, then `SHELL`, then the macOS default.
    public static func current(environment: [String: String] = ProcessInfo.processInfo.environment) -> ShellKind {
        if let entry = getpwuid(getuid()), let shell = entry.pointee.pw_shell {
            let path = String(cString: shell)
            if !path.isEmpty { return detect(shellPath: path) }
        }
        return detect(shellPath: environment["SHELL"] ?? "/bin/zsh")
    }

    public var name: String {
        switch self {
        case .zsh: "zsh"
        case .bash: "bash"
        case .unsupported(let name): name
        }
    }
}

public struct TerminalCommandStatus: Equatable, Sendable {
    public enum Command: Equatable, Sendable {
        /// This build has no packaged xq to copy (a bare development executable).
        case sourceUnavailable
        case notInstalled
        /// Present, installed by XcodeQueue and identical to the packaged xq.
        case current
        /// Installed by XcodeQueue earlier, now older than the packaged xq.
        case outdated
        /// Installed by XcodeQueue earlier and since deleted.
        case missing
        /// Something else occupies the location. It is never replaced.
        case conflict(String)
    }

    public enum PathSetup: Equatable, Sendable {
        /// New Terminal windows put the command directory on PATH, via this file.
        case configured(file: String)
        case notConfigured(file: String)
        case unsupportedShell(String)
    }

    public var command: Command
    public var path: PathSetup
    /// XcodeQueue's own record says it installed the command before.
    public var wasInstalled: Bool
    /// Another `xq` elsewhere on the search path that this one may shadow or lose to.
    public var otherCommand: String?

    public var isCurrent: Bool {
        if case .unsupportedShell = path { return command == .current }
        if case .notConfigured = path { return false }
        return command == .current
    }

    /// Something XcodeQueue can fix with the restore action.
    public var canRepair: Bool {
        switch command {
        case .conflict, .sourceUnavailable: false
        case .notInstalled, .missing, .outdated: true
        case .current: if case .notConfigured = path { true } else { false }
        }
    }

    /// XcodeQueue set the command up before and it no longer works as it did.
    public var needsRestore: Bool { wasInstalled && !isCurrent && canRepair }
}

public struct TerminalCommandPlan: Equatable, Sendable {
    /// What confirming will do.
    public var actions: [String] = []
    /// Things that will be left alone, with the reason.
    public var notes: [String] = []
    public var isEmpty: Bool { actions.isEmpty }
}

public struct TerminalCommandOutcome: Equatable, Sendable {
    public var changed: [String] = []
    public var unchanged: [String] = []
    public var warnings: [String] = []
    public var errors: [String] = []
    /// Set when an existing file was left alone.
    public var conflict: String?
    public var status: TerminalCommandStatus

    public var isSuccess: Bool { errors.isEmpty && conflict == nil }
}

/// Installs a standalone copy of the packaged `xq` into `~/.local/bin` and puts
/// that directory on PATH for new Terminal sessions through one appended block
/// in the user's shell startup file. Nothing here uses `sudo`.
///
/// - The copy is independent of the app: moving or deleting the app does not
///   affect it.
/// - XcodeQueue replaces the command only when its own record (the hash it wrote)
///   matches the file on disk, so a different program, a symbolic link or a file
///   the user edited is reported and kept.
/// - Startup files are only appended to. Existing PATH settings that already add
///   `~/.local/bin` anywhere in the shell's files are respected, and repeating the
///   setup changes nothing.
public struct TerminalCommandInstaller: Sendable {
    public var home: URL
    /// The xq packaged in the app. `nil` when running outside the app bundle.
    public var source: URL?
    public var shell: ShellKind
    public var environment: [String: String]
    public var runner: any CommandRunning
    /// Places other than PATH searched for an `xq` this one could be confused with.
    public var extraSearchDirectories: [String]

    public static let startMarker = "# XcodeQueue: put the xq command on PATH for new terminals."
    private static let pathLine =
        #"case ":$PATH:" in *":$HOME/.local/bin:"*) ;; *) export PATH="$HOME/.local/bin:$PATH" ;; esac"#

    public init(
        home: URL = URL(fileURLWithPath: UserHome.path(), isDirectory: true),
        source: URL? = BundledCLI.locate(),
        shell: ShellKind = .current(),
        environment: [String: String] = ProcessInfo.processInfo.environment,
        runner: any CommandRunning = ProcessCommandRunner(),
        extraSearchDirectories: [String] = ["/opt/homebrew/bin", "/usr/local/bin"]
    ) {
        self.home = home; self.source = source; self.shell = shell
        self.environment = environment; self.runner = runner
        self.extraSearchDirectories = extraSearchDirectories
    }

    public var commandURL: URL { home.appendingPathComponent(".local/bin/xq") }
    var manifestURL: URL { home.appendingPathComponent(".local/share/xcodequeue/terminal-command.json") }

    public func display(_ url: URL) -> String { display(url.path) }
    public func display(_ path: String) -> String {
        path.hasPrefix(home.path + "/") ? "~" + path.dropFirst(home.path.count) : path
    }

    // MARK: Read-only inspection

    public func inspect() -> TerminalCommandStatus {
        let record = readRecord()
        return TerminalCommandStatus(
            command: classifyCommand(record: record), path: pathSetup(),
            wasInstalled: record != nil, otherCommand: otherCommand())
    }

    public func plan() -> TerminalCommandPlan { plan(for: inspect()) }

    public func plan(for status: TerminalCommandStatus) -> TerminalCommandPlan {
        var plan = TerminalCommandPlan()
        let command = display(commandURL)
        switch status.command {
        case .notInstalled, .missing: plan.actions.append("Copy xq to \(command)")
        case .outdated: plan.actions.append("Update xq at \(command) to the version in this app")
        case .current: break
        case .sourceUnavailable: plan.notes.append("This copy of the app does not include xq to install.")
        case .conflict(let reason):
            plan.notes.append("\(reason) It will be left as it is, and PATH will not be changed.")
        }
        switch status.command {
        case .conflict, .sourceUnavailable: break
        default:
            switch status.path {
            case .notConfigured(let file):
                plan.actions.append("Add ~/.local/bin to PATH in \(display(file)) (new Terminal windows)")
            case .unsupportedShell(let name):
                plan.notes.append("\(name) is not configured automatically. Add ~/.local/bin to its PATH yourself.")
            case .configured: break
            }
        }
        if let other = status.otherCommand, !plan.actions.isEmpty {
            plan.notes.append("Another xq exists at \(display(other)). Terminal uses whichever comes first on PATH.")
        }
        return plan
    }

    // MARK: Apply (explicit user action only)

    /// Copies, refreshes or restores the command and the PATH setting, as needed.
    /// Repeating it changes nothing.
    public func apply() async -> TerminalCommandOutcome {
        let commandName = display(commandURL)
        var outcome = TerminalCommandOutcome(status: inspect())
        guard let source else {
            outcome.errors.append("This copy of the app does not include xq to install.")
            return outcome
        }
        switch outcome.status.command {
        case .conflict(let reason):
            outcome.conflict = reason
            outcome.warnings.append("\(commandName) was not changed and PATH was not edited.")
            return outcome
        case .sourceUnavailable:
            return outcome
        case .current:
            outcome.unchanged.append("\(commandName) is already installed")
            recordInstallIfNeeded()
        case .notInstalled, .missing, .outdated:
            let fresh = outcome.status.command != .outdated
            do {
                try writeCommand(from: source)
                try writeRecord(hash: try Self.sha256(of: commandURL))
                if let failure = await verify() {
                    if fresh { try? FileManager.default.removeItem(at: commandURL) }
                    outcome.errors.append(failure)
                    outcome.status = inspect()
                    return outcome
                }
                outcome.changed.append(
                    (outcome.status.command == .outdated ? "Updated " : "Copied xq to ") + commandName)
            } catch {
                outcome.errors.append("Could not write \(commandName): \(error.localizedDescription)")
                outcome.status = inspect()
                return outcome
            }
        }
        if outcome.errors.isEmpty { applyPath(&outcome) }
        outcome.status = inspect()
        if let other = outcome.status.otherCommand {
            outcome.warnings.append("Another xq exists at \(display(other)). Terminal uses whichever comes first on PATH.")
        }
        return outcome
    }

    private func recordInstallIfNeeded() {
        // An identical file with no record is adopted, so later updates are allowed.
        guard readRecord() == nil, let hash = try? Self.sha256(of: commandURL) else { return }
        try? writeRecord(hash: hash)
    }

    private func applyPath(_ outcome: inout TerminalCommandOutcome) {
        switch outcome.status.path {
        case .configured(let file):
            outcome.unchanged.append("PATH already includes ~/.local/bin (\(display(file)))")
        case .unsupportedShell(let name):
            outcome.warnings.append("\(name) is not configured automatically. Add ~/.local/bin to its PATH yourself, then open a new terminal.")
        case .notConfigured(let file):
            do {
                try appendPathBlock(to: URL(fileURLWithPath: file))
                outcome.changed.append("Added ~/.local/bin to PATH in \(display(file))")
            } catch {
                outcome.errors.append("Could not update \(display(file)): \(error.localizedDescription). Add ~/.local/bin to PATH yourself.")
            }
        }
    }

    // MARK: Command file

    private struct Record: Codable { var path: String; var sha256: String }

    private func readRecord() -> Record? {
        guard let data = try? Data(contentsOf: manifestURL),
              let record = try? JSONDecoder().decode(Record.self, from: data) else { return nil }
        return record
    }

    private func writeRecord(hash: String) throws {
        try FileManager.default.createDirectory(
            at: manifestURL.deletingLastPathComponent(), withIntermediateDirectories: true)
        let data = try JSONEncoder().encode(Record(path: commandURL.path, sha256: hash))
        try data.write(to: manifestURL, options: .atomic)
    }

    static func sha256(of url: URL) throws -> String {
        let data = try Data(contentsOf: url, options: .mappedIfSafe)
        return SHA256.hash(data: data).map { String(format: "%02x", $0) }.joined()
    }

    private func classifyCommand(record: Record?) -> TerminalCommandStatus.Command {
        let fm = FileManager.default
        guard let attributes = try? fm.attributesOfItem(atPath: commandURL.path) else {
            if source == nil { return .sourceUnavailable }
            return record == nil ? .notInstalled : .missing
        }
        let name = display(commandURL)
        switch attributes[.type] as? FileAttributeType {
        case .typeRegular?: break
        case .typeSymbolicLink?: return .conflict("\(name) is a symbolic link to another program.")
        default: return .conflict("\(name) is not a regular file.")
        }
        guard let onDisk = try? Self.sha256(of: commandURL) else {
            return .conflict("\(name) could not be read.")
        }
        let packaged = source.flatMap { try? Self.sha256(of: $0) }
        if packaged == onDisk { return .current }
        // Ours but not the packaged version. With no readable packaged copy there is nothing newer to offer.
        if record?.sha256 == onDisk { return packaged == nil ? .current : .outdated }
        return .conflict("\(name) is a different program that XcodeQueue did not install.")
    }

    /// Atomic replacement in the destination folder, so a running `xq` or a
    /// failed copy never leaves a half-written command.
    private func writeCommand(from source: URL) throws {
        let fm = FileManager.default
        let directory = commandURL.deletingLastPathComponent()
        try fm.createDirectory(at: directory, withIntermediateDirectories: true)
        let temporary = directory.appendingPathComponent(".xq-\(UUID().uuidString).tmp")
        // Read and write the bytes rather than copying the file, so a download
        // quarantine mark on the app's copy is not carried over to the user's.
        try Data(contentsOf: source).write(to: temporary)
        do {
            try fm.setAttributes([.posixPermissions: 0o755], ofItemAtPath: temporary.path)
            guard rename(temporary.path, commandURL.path) == 0 else {
                throw NSError(domain: NSPOSIXErrorDomain, code: Int(errno))
            }
        } catch {
            try? fm.removeItem(at: temporary)
            throw error
        }
    }

    /// Runs the installed copy once. A copy that cannot start is not left behind.
    private func verify() async -> String? {
        do {
            let result = try await runner.run(
                executable: commandURL, arguments: ["--help"], workingDirectory: home, timeout: 10)
            if result.timedOut { return "The installed xq did not respond." }
            return result.exitCode == 0 ? nil : "The installed xq exited with status \(result.exitCode)."
        } catch {
            return "The installed xq could not start: \(error.localizedDescription)"
        }
    }

    // MARK: PATH

    private var shellFiles: (writeTarget: URL, all: [URL])? {
        switch shell {
        case .zsh:
            var directory = home
            if let zdotdir = environment["ZDOTDIR"], zdotdir.hasPrefix("/") {
                directory = URL(fileURLWithPath: zdotdir, isDirectory: true)
            }
            let all = [".zshenv", ".zprofile", ".zshrc", ".zlogin"].map { directory.appendingPathComponent($0) }
            // zshenv is read by every zsh, interactive or not, so hooks started
            // by agents see the command as well as Terminal windows.
            return (directory.appendingPathComponent(".zshenv"), all)
        case .bash:
            let login = [".bash_profile", ".bash_login", ".profile"].map { home.appendingPathComponent($0) }
            // Terminal starts login shells, which read only the first of these.
            let target = login.first { FileManager.default.fileExists(atPath: $0.path) } ?? login[0]
            return (target, login + [home.appendingPathComponent(".bashrc")])
        case .unsupported: return nil
        }
    }

    private func pathSetup() -> TerminalCommandStatus.PathSetup {
        guard let files = shellFiles else { return .unsupportedShell(shell.name) }
        if let existing = files.all.first(where: { Self.addsLocalBinToPath($0) }) {
            return .configured(file: existing.path)
        }
        return .notConfigured(file: files.writeTarget.path)
    }

    /// True when a non-comment line assigns PATH and mentions `.local/bin`.
    static func addsLocalBinToPath(_ url: URL) -> Bool {
        guard let data = try? Data(contentsOf: url) else { return false }
        return String(decoding: data, as: UTF8.self).split(whereSeparator: \.isNewline).contains { line in
            let trimmed = line.drop { $0 == " " || $0 == "\t" }
            return !trimmed.hasPrefix("#") && trimmed.contains("PATH") && trimmed.contains(".local/bin")
        }
    }

    private func appendPathBlock(to file: URL) throws {
        let fm = FileManager.default
        var prefix = ""
        if fm.fileExists(atPath: file.path) {
            let handle = try FileHandle(forUpdating: file)
            defer { try? handle.close() }
            let end = try handle.seekToEnd()
            if end > 0 {
                try handle.seek(toOffset: end - 1)
                if try handle.read(upToCount: 1) != Data("\n".utf8) { prefix = "\n" }
                prefix += "\n"
            }
            try handle.seekToEnd()
            try handle.write(contentsOf: Data((prefix + Self.block).utf8))
        } else {
            try fm.createDirectory(at: file.deletingLastPathComponent(), withIntermediateDirectories: true)
            guard fm.createFile(atPath: file.path, contents: Data(Self.block.utf8),
                                attributes: [.posixPermissions: 0o644]) else {
                throw NSError(domain: NSCocoaErrorDomain, code: NSFileWriteUnknownError)
            }
        }
    }

    private static var block: String { "\(startMarker)\n\(pathLine)\n" }

    /// First `xq` on the usual search directories other than the installed one.
    private func otherCommand() -> String? {
        let fromPath = (environment["PATH"] ?? "").split(separator: ":").map(String.init).filter { $0.hasPrefix("/") }
        let directories = fromPath + extraSearchDirectories
        var seen = Set<String>()
        for directory in directories where seen.insert(directory).inserted {
            let path = directory + "/xq"
            if path != commandURL.path, ExecutableLocator.fileIsExecutable(path) { return path }
        }
        return nil
    }
}
