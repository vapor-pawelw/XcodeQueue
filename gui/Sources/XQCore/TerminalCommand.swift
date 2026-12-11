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
    public static func loginShellPath(environment: [String: String] = ProcessInfo.processInfo.environment) -> String {
        if let entry = getpwuid(getuid()), let shell = entry.pointee.pw_shell {
            let path = String(cString: shell)
            if !path.isEmpty { return path }
        }
        return environment["SHELL"] ?? "/bin/zsh"
    }

    public static func current(environment: [String: String] = ProcessInfo.processInfo.environment) -> ShellKind {
        detect(shellPath: loginShellPath(environment: environment))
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
        /// Every startup file the shell reads for new sessions carries
        /// XcodeQueue's block, which puts the command folder first on PATH.
        case configured(files: [String])
        /// These startup files still need the block. An entry may describe a
        /// file instead of naming it when its location is not verified yet (a
        /// `.zprofile` in a ZDOTDIR that `.zshenv` sets).
        case notConfigured(files: [String])
        /// A startup file that needs the block cannot be edited safely, such as
        /// a broken symbolic link. It is left as it is.
        case blocked(file: String, reason: String)
        case unsupportedShell(String)
    }

    public var command: Command
    public var path: PathSetup
    /// XcodeQueue's own record says it installed the command before.
    public var wasInstalled: Bool
    /// Another `xq` elsewhere on the search path. XcodeQueue's PATH block puts
    /// its own copy ahead of it in new shells.
    public var otherCommand: String?
    /// Found by the last install or restore, which starts real shells to check:
    /// a new shell still finds another `xq` or none, because something that runs
    /// after XcodeQueue's block changes PATH again. Kept in XcodeQueue's record
    /// and shown until a startup file or the command changes.
    public var startupIssue: String?

    public init(
        command: Command, path: PathSetup, wasInstalled: Bool,
        otherCommand: String? = nil, startupIssue: String? = nil
    ) {
        self.command = command; self.path = path; self.wasInstalled = wasInstalled
        self.otherCommand = otherCommand; self.startupIssue = startupIssue
    }

    public var isCurrent: Bool {
        guard command == .current, startupIssue == nil else { return false }
        switch path {
        case .configured, .unsupportedShell: return true
        case .notConfigured, .blocked: return false
        }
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
    /// Set when an existing file was left alone, or when new shells would still
    /// not run the installed command.
    public var conflict: String?
    public var status: TerminalCommandStatus

    public var isSuccess: Bool { errors.isEmpty && conflict == nil }
}

/// Installs a standalone copy of the packaged `xq` into `~/.local/bin` and puts
/// that directory first on PATH for new shells through one marked block in each
/// startup file the shell reads. Nothing here uses `sudo`.
///
/// - The copy is independent of the app: moving or deleting the app does not
///   affect it.
/// - XcodeQueue replaces the command only when its own record (the hash it wrote)
///   matches the file on disk, so a different program, a symbolic link or a file
///   the user edited is reported and kept.
/// - Startup files: zsh gets the block in `.zshenv` (every zsh, including agent
///   hooks) and in `.zprofile`, which runs after macOS's `/etc/zprofile` has
///   reordered PATH with `path_helper`. bash gets it in the login file bash
///   actually reads and in `.bashrc`. The block moves `~/.local/bin` to the front
///   rather than only adding it, so `/usr/local/bin` or Homebrew cannot put an
///   older `xq` ahead. Existing content is never rewritten: the block is appended,
///   or only the text between its own markers is replaced. Symbolic links are
///   followed only to a regular file the user owns; anything else is reported.
/// - Install and restore start real shells afterwards to check which `xq` they
///   find, so a later setting that changes PATH again is reported, not hidden.
/// - Inspecting and planning never start a shell or write anything: a user's
///   `.zshenv` is only ever run by the explicit install or restore action.
public struct TerminalCommandInstaller: Sendable {
    public var home: URL
    /// The xq packaged in the app. `nil` when running outside the app bundle.
    public var source: URL?
    public var shell: ShellKind
    /// The shell program used for checks. Defaults to the login shell when it is
    /// of the same kind, else the system copy.
    public var shellExecutable: URL?
    public var environment: [String: String]
    public var runner: any CommandRunning
    /// Places other than PATH searched for an `xq` this one could be confused with.
    public var extraSearchDirectories: [String]

    public static let startMarker = "# >>> XcodeQueue: put the xq command on PATH >>>"
    public static let endMarker = "# <<< XcodeQueue: xq command <<<"

    public init(
        home: URL = URL(fileURLWithPath: UserHome.path(), isDirectory: true),
        source: URL? = BundledCLI.locate(),
        shell: ShellKind = .current(),
        shellExecutable: URL? = nil,
        environment: [String: String] = ProcessInfo.processInfo.environment,
        runner: any CommandRunning = ProcessCommandRunner(),
        extraSearchDirectories: [String] = ["/opt/homebrew/bin", "/usr/local/bin"]
    ) {
        self.home = home; self.source = source; self.shell = shell
        self.environment = environment; self.runner = runner
        self.extraSearchDirectories = extraSearchDirectories
        if let shellExecutable {
            self.shellExecutable = shellExecutable
        } else {
            let login = ShellKind.loginShellPath(environment: environment)
            switch shell {
            case .zsh, .bash:
                self.shellExecutable = URL(fileURLWithPath:
                    ShellKind.detect(shellPath: login) == shell && FileManager.default.isExecutableFile(atPath: login)
                        ? login : "/bin/\(shell.name)")
            case .unsupported: self.shellExecutable = nil
            }
        }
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
        let check = record?.check.flatMap { $0.fingerprint == startupFingerprint() ? $0 : nil }
        return TerminalCommandStatus(
            command: classifyCommand(record: record), path: pathSetup(),
            wasInstalled: record != nil, otherCommand: otherCommand(), startupIssue: check?.issue)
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
            case .notConfigured(let files):
                plan.actions.append(
                    "Put ~/.local/bin first on PATH in \(Self.list(files.map(display))) (new Terminal windows and agent hooks)")
            case .blocked(_, let reason):
                plan.notes.append("\(reason) It will be left as it is. Add ~/.local/bin to PATH yourself.")
            case .unsupportedShell(let name):
                plan.notes.append("\(name) is not configured automatically. Add ~/.local/bin to its PATH yourself.")
            case .configured: break
            }
        }
        if let other = status.otherCommand, !plan.actions.isEmpty {
            plan.notes.append("Another xq at \(display(other)) is left alone. New shells will find \(command) first.")
        }
        return plan
    }

    private static func list(_ items: [String]) -> String {
        items.count <= 1 ? items.joined() : items.dropLast().joined(separator: ", ") + " and " + items.last!
    }

    // MARK: Apply (explicit user action only)

    /// Copies, refreshes or restores the command and the PATH setting, as needed,
    /// then checks what new shells find. Repeating it changes nothing.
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
            do {
                // The new copy is started before it takes the command's place,
                // so a failure leaves the previous state, record included.
                let hash = try await installCommand(from: source)
                try writeRecord(hash: hash)
                outcome.changed.append(
                    (outcome.status.command == .outdated ? "Updated " : "Copied xq to ") + commandName)
            } catch let failure as InstallFailure {
                outcome.errors.append(failure.message)
                outcome.status = inspect()
                return outcome
            } catch {
                outcome.errors.append("Could not write \(commandName): \(error.localizedDescription)")
                outcome.status = inspect()
                return outcome
            }
        }
        // Only here, in the explicit action, is the user's .zshenv run to learn
        // where it moves ZDOTDIR. The answer is kept in the record so later
        // read-only inspections can use it without starting a shell.
        let profileDirectory = await resolveProfileDirectory()
        applyPath(&outcome, profileDirectory: profileDirectory)
        rememberProfileDirectory(profileDirectory)
        outcome.status = inspect()
        if outcome.errors.isEmpty, outcome.status.command == .current {
            let issue = await checkNewShells()
            if var record = readRecord() {
                record.check = Record.Check(fingerprint: startupFingerprint(), issue: issue)
                try? writeRecord(record)
            }
            outcome.status.startupIssue = issue
            if let issue { outcome.conflict = outcome.conflict ?? issue }
        }
        if let other = outcome.status.otherCommand, outcome.status.startupIssue == nil {
            outcome.unchanged.append("Another xq at \(display(other)) was left alone. New shells find \(commandName) first.")
        }
        return outcome
    }

    private func recordInstallIfNeeded() {
        // An identical file with no record is adopted, so later updates are allowed.
        guard readRecord() == nil, let hash = try? Self.sha256(of: commandURL) else { return }
        try? writeRecord(hash: hash)
    }

    private func applyPath(_ outcome: inout TerminalCommandOutcome, profileDirectory: URL?) {
        guard let locations = startupLocations(profileDirectory: profileDirectory) else {
            outcome.warnings.append("\(shell.name) is not configured automatically. Add ~/.local/bin to its PATH yourself, then open a new terminal.")
            return
        }
        if let unresolved = locations.unresolved {
            let reason = "zsh did not say where to find \(unresolved)."
            outcome.conflict = outcome.conflict ?? reason
            outcome.warnings.append("\(reason) Add ~/.local/bin to PATH there yourself.")
        }
        var updated: [String] = [], current: [String] = []
        for file in locations.files.map({ StartupFile(url: $0, state: state(of: $0)) }) {
            let name = display(file.url)
            switch file.state {
            case .current: current.append(name)
            case .unsafe(let reason):
                outcome.conflict = outcome.conflict ?? reason
                outcome.warnings.append("\(name) was left as it is. Add ~/.local/bin to PATH there yourself.")
            case .absent, .withoutBlock, .stale:
                do {
                    try write(file)
                    updated.append(name)
                } catch {
                    outcome.errors.append("Could not update \(name): \(error.localizedDescription). Add ~/.local/bin to PATH yourself.")
                }
            }
        }
        if !updated.isEmpty { outcome.changed.append("Put ~/.local/bin first on PATH in \(Self.list(updated))") }
        if !current.isEmpty { outcome.unchanged.append("PATH setting already present in \(Self.list(current))") }
    }

    // MARK: Command file

    private struct Record: Codable {
        struct Check: Codable { var fingerprint: String; var issue: String? }
        /// Where zsh looked for `.zprofile` after running a `.zshenv` that
        /// mentions ZDOTDIR, valid only for the same `.zshenv`, shell and
        /// starting ZDOTDIR (`key`).
        struct ProfileDirectory: Codable { var key: String; var path: String }
        var path: String
        var sha256: String
        /// What new shells found after the last install or restore.
        var check: Check?
        var profileDirectory: ProfileDirectory?
    }
    private struct InstallFailure: Error { var message: String }

    private func readRecord() -> Record? {
        guard let data = try? Data(contentsOf: manifestURL),
              let record = try? JSONDecoder().decode(Record.self, from: data) else { return nil }
        return record
    }

    private func writeRecord(hash: String) throws {
        try writeRecord(Record(path: commandURL.path, sha256: hash))
    }

    private func writeRecord(_ record: Record) throws {
        try FileManager.default.createDirectory(
            at: manifestURL.deletingLastPathComponent(), withIntermediateDirectories: true)
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.sortedKeys]
        try encoder.encode(record).write(to: manifestURL, options: .atomic)
    }

    /// Changes whenever the command or any startup file the shell may read
    /// changes, so a stored check result is never shown for a different setup.
    private func startupFingerprint() -> String {
        var hasher = SHA256()
        var urls = [commandURL]
        switch shell {
        case .zsh:
            let directories = Set((startupLocations()?.files ?? []).map { $0.deletingLastPathComponent() } + [home])
            for directory in directories.sorted(by: { $0.path < $1.path }) {
                urls += [".zshenv", ".zprofile", ".zshrc", ".zlogin"].map { directory.appendingPathComponent($0) }
            }
        case .bash:
            urls += [".bash_profile", ".bash_login", ".profile", ".bashrc"].map { home.appendingPathComponent($0) }
        case .unsupported: break
        }
        for url in urls {
            hasher.update(data: Data(url.path.utf8))
            hasher.update(data: (try? Data(contentsOf: url)).map { Data([1]) + $0 } ?? Data([0]))
        }
        return hasher.finalize().map { String(format: "%02x", $0) }.joined()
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

    /// Writes the copy next to the destination, starts it once, then renames it
    /// into place atomically. A copy that cannot start never replaces anything,
    /// and a running `xq` never sees a half-written file. Returns its hash.
    private func installCommand(from source: URL) async throws -> String {
        let fm = FileManager.default
        let directory = commandURL.deletingLastPathComponent()
        try fm.createDirectory(at: directory, withIntermediateDirectories: true)
        let temporary = directory.appendingPathComponent(".xq-\(UUID().uuidString).tmp")
        defer { try? fm.removeItem(at: temporary) }
        // Read and write the bytes rather than copying the file, so a download
        // quarantine mark on the app's copy is not carried over to the user's.
        let bytes = try Data(contentsOf: source)
        try bytes.write(to: temporary, options: .withoutOverwriting)
        try fm.setAttributes([.posixPermissions: 0o755], ofItemAtPath: temporary.path)
        if let failure = await verify(temporary) { throw InstallFailure(message: failure) }
        guard rename(temporary.path, commandURL.path) == 0 else {
            throw NSError(domain: NSPOSIXErrorDomain, code: Int(errno))
        }
        return SHA256.hash(data: bytes).map { String(format: "%02x", $0) }.joined()
    }

    private func verify(_ executable: URL) async -> String? {
        do {
            let result = try await runner.run(
                executable: executable, arguments: ["--help"], workingDirectory: home, timeout: 10)
            if result.timedOut { return "The installed xq did not respond." }
            return result.exitCode == 0 ? nil : "The installed xq exited with status \(result.exitCode)."
        } catch {
            return "The installed xq could not start: \(error.localizedDescription)"
        }
    }

    // MARK: Startup files

    struct StartupFile {
        enum State: Equatable {
            case absent
            case withoutBlock(String)
            case current
            /// XcodeQueue's markers with other text between them (an older block).
            case stale(String)
            case unsafe(String)
        }
        var url: URL
        var state: State
    }

    /// The managed PATH line for this shell. zsh edits its `path` array; bash
    /// files may also be read by `sh`, so their line is POSIX (and bash 3.2) safe.
    private var pathLines: [String] {
        switch shell {
        case .zsh:
            return [#"path=("$HOME/.local/bin" ${path:#"$HOME/.local/bin"}); export PATH"#]
        case .bash, .unsupported:
            return [
                #"_xq_path=":$PATH:""#,
                #"while case $_xq_path in *":$HOME/.local/bin:"*) true ;; *) false ;; esac; do _xq_path="${_xq_path%%":$HOME/.local/bin:"*}:${_xq_path#*":$HOME/.local/bin:"}"; done"#,
                #"_xq_path="${_xq_path#:}"; _xq_path="${_xq_path%:}""#,
                #"PATH="$HOME/.local/bin${_xq_path:+:$_xq_path}"; export PATH; unset _xq_path"#,
            ]
        }
    }

    var block: String {
        ([Self.startMarker, "# Added by XcodeQueue. Keeps ~/.local/bin first on PATH so new shells run its xq."]
            + pathLines + [Self.endMarker]).joined(separator: "\n") + "\n"
    }

    /// The startup files that need the block. `unresolved` describes a file
    /// whose location is not known without running the user's `.zshenv`.
    struct StartupLocations: Equatable {
        var files: [URL]
        var unresolved: String?
    }

    /// Read-only: never starts a shell. When `.zshenv` mentions ZDOTDIR, the
    /// `.zprofile` folder comes from `profileDirectory` (found by `apply`) or
    /// from the record of the last install for this same `.zshenv`; otherwise
    /// it is reported as unresolved rather than guessed.
    func startupLocations(profileDirectory: URL? = nil) -> StartupLocations? {
        switch shell {
        case .zsh:
            let envDirectory = zshenvDirectory
            let zshenv = envDirectory.appendingPathComponent(".zshenv")
            guard let key = profileDirectoryKey() else {
                // `.zshenv` cannot move ZDOTDIR, so the login files stay beside it.
                return StartupLocations(files: [zshenv, envDirectory.appendingPathComponent(".zprofile")])
            }
            let known = profileDirectory?.path
                ?? readRecord()?.profileDirectory.flatMap { $0.key == key ? $0.path : nil }
            guard let known else {
                return StartupLocations(
                    files: [zshenv], unresolved: "the .zprofile in the ZDOTDIR that \(display(zshenv)) sets")
            }
            return StartupLocations(files: [
                zshenv, URL(fileURLWithPath: known, isDirectory: true).appendingPathComponent(".zprofile")])
        case .bash:
            // Login shells (Terminal) read only the first readable of these;
            // interactive non-login shells read .bashrc.
            let login = [".bash_profile", ".bash_login", ".profile"].map { home.appendingPathComponent($0) }
            let target = login.first { access($0.path, R_OK) == 0 } ?? login[0]
            return StartupLocations(files: [target, home.appendingPathComponent(".bashrc")])
        case .unsupported: return nil
        }
    }

    private var zshenvDirectory: URL {
        if let zdotdir = environment["ZDOTDIR"], zdotdir.hasPrefix("/") {
            return URL(fileURLWithPath: zdotdir, isDirectory: true)
        }
        return home
    }

    /// Identifies a `.zshenv` that may move ZDOTDIR, together with what else
    /// decides where it points. `nil` when `.zshenv` does not mention ZDOTDIR
    /// (or is missing or unsafe, so it is not read or run).
    private func profileDirectoryKey() -> String? {
        let zshenv = zshenvDirectory.appendingPathComponent(".zshenv")
        let text: String
        switch state(of: zshenv) {
        case .withoutBlock(let t), .stale(let t): text = t
        case .current:
            guard let t = try? String(contentsOf: zshenv, encoding: .utf8) else { return nil }
            text = t
        case .absent, .unsafe: return nil
        }
        guard text.contains("ZDOTDIR") else { return nil }
        let parts = [home.path, zshenv.path, shellExecutable?.path ?? "", environment["ZDOTDIR"] ?? "", text]
        return SHA256.hash(data: Data(parts.joined(separator: "\u{0}").utf8))
            .map { String(format: "%02x", $0) }.joined()
    }

    private func pathSetup() -> TerminalCommandStatus.PathSetup {
        guard let locations = startupLocations() else { return .unsupportedShell(shell.name) }
        let files = locations.files.map { StartupFile(url: $0, state: state(of: $0)) }
        for file in files { if case .unsafe(let reason) = file.state { return .blocked(file: file.url.path, reason: reason) } }
        let missing = files.filter { $0.state != .current }.map(\.url.path) + (locations.unresolved.map { [$0] } ?? [])
        return missing.isEmpty ? .configured(files: files.map(\.url.path)) : .notConfigured(files: missing)
    }

    /// Reads a startup file without changing it. A symbolic link is acceptable
    /// only when it leads to a regular file owned by the user, since the edit
    /// goes to that file and the link itself is kept.
    func state(of url: URL) -> StartupFile.State {
        let name = display(url)
        var info = stat()
        if lstat(url.path, &info) != 0 {
            return errno == ENOENT ? .absent : .unsafe("\(name) could not be inspected.")
        }
        if (info.st_mode & S_IFMT) == S_IFLNK {
            var target = stat()
            guard stat(url.path, &target) == 0 else {
                return .unsafe("\(name) is a symbolic link to a file that does not exist.")
            }
            guard (target.st_mode & S_IFMT) == S_IFREG else {
                return .unsafe("\(name) is a symbolic link to something that is not a regular file.")
            }
            info = target
        } else if (info.st_mode & S_IFMT) != S_IFREG {
            return .unsafe("\(name) is not a regular file.")
        }
        guard info.st_uid == getuid() else { return .unsafe("\(name) belongs to another user.") }
        guard let data = try? Data(contentsOf: url), let text = String(data: data, encoding: .utf8) else {
            return .unsafe("\(name) could not be read as text.")
        }
        let lines = text.components(separatedBy: "\n")
        let starts = lines.indices.filter { lines[$0] == Self.startMarker }
        let ends = lines.indices.filter { lines[$0] == Self.endMarker }
        if starts.isEmpty && ends.isEmpty { return .withoutBlock(text) }
        guard starts.count == 1, ends.count == 1, starts[0] < ends[0] else {
            return .unsafe("\(name) has an incomplete or repeated XcodeQueue block. Remove it by hand.")
        }
        let existing = lines[starts[0]...ends[0]].joined(separator: "\n") + "\n"
        return existing == block ? .current : .stale(text)
    }

    private func write(_ file: StartupFile) throws {
        switch file.state {
        case .absent:
            try FileManager.default.createDirectory(
                at: file.url.deletingLastPathComponent(), withIntermediateDirectories: true)
            // Never follows or replaces anything that appeared meanwhile.
            let fd = open(file.url.path, O_WRONLY | O_CREAT | O_EXCL | O_NOFOLLOW, 0o644)
            guard fd >= 0 else { throw NSError(domain: NSPOSIXErrorDomain, code: Int(errno)) }
            let handle = FileHandle(fileDescriptor: fd, closeOnDealloc: true)
            try handle.write(contentsOf: Data(block.utf8))
            try handle.close()
        case .withoutBlock(let text):
            // Appending keeps every existing byte, its permissions, and a
            // symbolic link pointing at it.
            var prefix = ""
            if !text.isEmpty { prefix = text.hasSuffix("\n") ? "\n" : "\n\n" }
            let fd = open(file.url.path, O_WRONLY | O_APPEND)
            guard fd >= 0 else { throw NSError(domain: NSPOSIXErrorDomain, code: Int(errno)) }
            let handle = FileHandle(fileDescriptor: fd, closeOnDealloc: true)
            try handle.write(contentsOf: Data((prefix + block).utf8))
            try handle.close()
        case .stale(let text):
            // Only the text between XcodeQueue's markers changes. The real file
            // behind a link is replaced atomically, keeping its mode.
            var lines = text.components(separatedBy: "\n")
            guard let start = lines.firstIndex(of: Self.startMarker),
                  let end = lines.firstIndex(of: Self.endMarker) else { return }
            lines.replaceSubrange(start...end, with: block.dropLast().components(separatedBy: "\n"))
            let target = file.url.resolvingSymlinksInPath()
            let mode = (try? FileManager.default.attributesOfItem(atPath: target.path)[.posixPermissions]) as? Int ?? 0o644
            let temporary = target.deletingLastPathComponent().appendingPathComponent(".\(target.lastPathComponent).xcodequeue-\(UUID().uuidString)")
            try Data(lines.joined(separator: "\n").utf8).write(to: temporary, options: .withoutOverwriting)
            do {
                try FileManager.default.setAttributes([.posixPermissions: mode], ofItemAtPath: temporary.path)
                guard rename(temporary.path, target.path) == 0 else {
                    throw NSError(domain: NSPOSIXErrorDomain, code: Int(errno))
                }
            } catch {
                try? FileManager.default.removeItem(at: temporary)
                throw error
            }
        case .current, .unsafe: break
        }
    }

    // MARK: Real shells

    /// Environment for shells started on the user's behalf: like a new Terminal
    /// window, with the system PATH rather than the app's.
    private var shellEnvironment: [String: String] {
        var env = environment.filter { ["USER", "LOGNAME", "LANG", "LC_ALL", "TMPDIR", "ZDOTDIR"].contains($0.key) }
        env["HOME"] = home.path
        env["PATH"] = "/usr/bin:/bin:/usr/sbin:/sbin"
        env["TERM"] = "dumb"
        if let shellExecutable { env["SHELL"] = shellExecutable.path }
        return env
    }

    /// Where zsh looks for `.zprofile` once `.zshenv` has run, asked of zsh
    /// itself. Runs the user's `.zshenv`, so it is called only from `apply`,
    /// only when `.zshenv` mentions ZDOTDIR, off the main thread and with a
    /// time limit. `nil` when not needed or zsh gives no usable answer.
    private func resolveProfileDirectory() async -> URL? {
        guard shell == .zsh, let shellExecutable, profileDirectoryKey() != nil else { return nil }
        guard let output = await Self.runShell(
            shellExecutable, ["-c", #"print -r -- "__XQ__${ZDOTDIR:-$HOME}""#],
            environment: shellEnvironment, directory: home, timeout: 5),
            let value = Self.marked(output), value.hasPrefix("/") else { return nil }
        return URL(fileURLWithPath: value, isDirectory: true)
    }

    /// Keeps the answer for read-only inspections, keyed to `.zshenv` as it
    /// is now (its XcodeQueue block does not touch ZDOTDIR).
    private func rememberProfileDirectory(_ directory: URL?) {
        guard var record = readRecord() else { return }
        record.profileDirectory = profileDirectoryKey().flatMap { key in
            directory.map { Record.ProfileDirectory(key: key, path: $0.path) }
        }
        try? writeRecord(record)
    }

    /// Starts the kinds of shell a user or agent gets and returns a sentence
    /// about the first one that does not find the installed command.
    func checkNewShells() async -> String? {
        guard let shellExecutable else { return nil }
        let modes: [([String], String)] = switch shell {
        case .zsh: [(["-l", "-i"], "New Terminal windows (zsh)"), (["-l"], "New zsh login shells"),
                    ([], "zsh scripts and agent hooks")]
        case .bash: [(["-l", "-i"], "New Terminal windows (bash)"), (["-l"], "New bash login shells"),
                     (["-i"], "New interactive bash shells")]
        case .unsupported: []
        }
        let expected = commandURL.resolvingSymlinksInPath().path
        for (flags, who) in modes {
            guard let output = await Self.runShell(
                shellExecutable, flags + ["-c", #"printf '\n__XQ__%s\n' "$(command -v xq)""#],
                environment: shellEnvironment, directory: home, timeout: 10),
                let found = Self.marked(output) else { continue }   // could not check: not a conflict
            if found.isEmpty {
                return "\(who) would not find xq: a startup setting that runs after XcodeQueue's replaces PATH."
            }
            if URL(fileURLWithPath: found).resolvingSymlinksInPath().path != expected {
                return "\(who) would run \(display(found)) instead of \(display(commandURL)), because a startup setting that runs after XcodeQueue's puts it first. Move that setting above the XcodeQueue block or remove the other xq."
            }
        }
        return nil
    }

    private static func marked(_ output: String) -> String? {
        output.components(separatedBy: "\n").last { $0.hasPrefix("__XQ__") }.map { String($0.dropFirst(6)) }
    }

    private final class Box: @unchecked Sendable { var data = Data() }

    /// Like `runShellBlocking`, waiting on a dispatch thread so the Swift
    /// concurrency pool is never blocked.
    static func runShell(
        _ executable: URL, _ arguments: [String], environment: [String: String], directory: URL,
        timeout: TimeInterval
    ) async -> String? {
        await withCheckedContinuation { continuation in
            DispatchQueue.global().async {
                continuation.resume(returning: runShellBlocking(
                    executable, arguments, environment: environment, directory: directory, timeout: timeout))
            }
        }
    }

    /// Runs a shell with no terminal and returns its output, or `nil` if it
    /// could not start or did not finish in time.
    static func runShellBlocking(
        _ executable: URL, _ arguments: [String], environment: [String: String], directory: URL,
        timeout: TimeInterval
    ) -> String? {
        let process = Process()
        process.executableURL = executable
        process.arguments = arguments
        process.environment = environment
        process.currentDirectoryURL = directory
        let out = Pipe()
        process.standardOutput = out
        process.standardError = FileHandle.nullDevice
        process.standardInput = FileHandle.nullDevice
        do { try process.run() } catch { return nil }
        try? out.fileHandleForWriting.close()
        let box = Box(), done = DispatchSemaphore(value: 0)
        let reader = out.fileHandleForReading
        DispatchQueue.global().async {
            box.data = reader.readDataToEndOfFile()
            done.signal()
        }
        if done.wait(timeout: .now() + timeout) == .timedOut {
            process.terminate()
            _ = done.wait(timeout: .now() + 2)
            return nil
        }
        process.waitUntilExit()
        return String(decoding: box.data, as: UTF8.self)
    }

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
