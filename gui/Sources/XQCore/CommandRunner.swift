import Darwin
import Foundation

public struct CommandResult: Sendable, Equatable {
    public var exitCode: Int32
    public var stdout: Data
    public var stderr: Data
    /// True if either stream exceeded the capture bound and was cut.
    public var truncated: Bool
    public var timedOut: Bool

    public var stdoutString: String { String(decoding: stdout, as: UTF8.self) }
    public var stderrString: String { String(decoding: stderr, as: UTF8.self) }
}

public protocol CommandRunning: Sendable {
    /// Run `executable` with `arguments` as an argv array. Never through a shell.
    func run(
        executable: URL, arguments: [String], workingDirectory: URL, timeout: TimeInterval
    ) async throws -> CommandResult
}

/// The default status budget covers full histories and legacy asset diagnostics.
/// Logs, other commands and stderr retain the smaller per-stream bound.
public struct ProcessCommandRunner: CommandRunning {
    private let environment: [String: String]
    private var extendPath = true
    private var limitOverride: Int?
    public var captureLimit: Int {
        get { limitOverride ?? 4 * 1024 * 1024 }
        set { limitOverride = newValue }
    }
    private var statusCaptureLimit: Int { limitOverride ?? 16 * 1024 * 1024 }

    /// An explicit limit applies to every stream, including status.
    public init(captureLimit: Int? = nil, environment: [String: String] = ProcessInfo.processInfo.environment) {
        self.limitOverride = captureLimit
        self.environment = environment
    }

    /// Shell verification must start with the supplied PATH. Adding the
    /// install directory here would hide a missing startup setting.
    init(captureLimit: Int, exactEnvironment: [String: String]) {
        self.init(captureLimit: captureLimit, environment: exactEnvironment)
        extendPath = false
    }

    /// Finder's PATH can omit git-lfs, even for read-only Git checks in xq.
    /// Preserve absolute search order and never search the selected repository
    /// via an empty or relative component. Only the spawned child sees this PATH.
    static func childEnvironment(
        _ inherited: [String: String],
        isDirectory: (String) -> Bool = { path in
            var directory: ObjCBool = false
            return FileManager.default.fileExists(atPath: path, isDirectory: &directory) && directory.boolValue
        }
    ) -> [String: String] {
        var environment = inherited
        var seen = Set<String>()
        var paths: [String] = []
        for component in (inherited["PATH"] ?? "").split(separator: ":") where component.first == "/" {
            var path = component
            while path.last == "/" && path != "/" { path.removeLast() }
            if seen.insert(String(path)).inserted { paths.append(String(component)) }
        }
        if paths.isEmpty { paths = ["/usr/bin", "/bin", "/usr/sbin", "/sbin"] }
        let home = UserHome.path(environment: inherited)
        let local = (home as NSString).appendingPathComponent(".local/bin")
        for path in [local, "/opt/homebrew/bin", "/usr/local/bin"]
            where !path.contains(":") && seen.insert(path).inserted && isDirectory(path) {
            paths.append(path)
        }
        environment["PATH"] = paths.joined(separator: ":")
        return environment
    }

    public func run(
        executable: URL, arguments: [String], workingDirectory: URL, timeout: TimeInterval
    ) async throws -> CommandResult {
        let readOnly = arguments.first == "status" || arguments.first == "logs"
            || arguments == ["--version"] || arguments == ["agents", "--json"]
            || (arguments.first == "doctor" && !arguments.contains("--probe-idle"))
        if readOnly { try Task.checkCancellation() }
        let out = Pipe(), err = Pipe()
        for pipe in [out, err] {
            let fd = pipe.fileHandleForReading.fileDescriptor
            guard fcntl(fd, F_SETFL, O_NONBLOCK) == 0 else {
                throw POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO)
            }
        }
        let pid = try launch(executable, arguments, workingDirectory, out, err)
        try? out.fileHandleForWriting.close()
        try? err.fileHandleForWriting.close()
        let capture = CommandCapture(
            pid: pid, stdout: out.fileHandleForReading, stderr: err.fileHandleForReading,
            stdoutLimit: arguments.first == "status" ? statusCaptureLimit : captureLimit,
            stderrLimit: captureLimit)
        // Superseded reads can stop promptly. Cancelling a UI task must not
        // interrupt a mutation that the CLI has already started.
        guard readOnly else { return await capture.result(timeout: timeout) }
        let result = await withTaskCancellationHandler {
            await capture.result(timeout: timeout)
        } onCancel: {
            capture.cancel()
        }
        try Task.checkCancellation()
        return result
    }

    /// Own the child until waitid so a timeout cannot signal a recycled PID.
    /// No shell, process-wide chdir, or file descriptors inherited from the GUI.
    private func launch(
        _ executable: URL, _ arguments: [String], _ directory: URL, _ out: Pipe, _ err: Pipe
    ) throws -> pid_t {
        func check(_ code: Int32) throws {
            if code != 0 { throw POSIXError(POSIXErrorCode(rawValue: code) ?? .EIO) }
        }

        let command = [executable.path] + arguments
        let child = extendPath ? Self.childEnvironment(environment) : environment
        let entries = child.map { "\($0.key)=\($0.value)" }
        guard !command.contains(where: { $0.utf8.contains(0) }), !directory.path.utf8.contains(0),
              !entries.contains(where: { $0.utf8.contains(0) }) else {
            throw POSIXError(.EINVAL)
        }
        var actions: posix_spawn_file_actions_t?
        try check(posix_spawn_file_actions_init(&actions))
        defer { posix_spawn_file_actions_destroy(&actions) }
        #if compiler(>=6.2)
        if #available(macOS 26, *) {
            try check(posix_spawn_file_actions_addchdir(&actions, directory.path))
        } else {
            try check(posix_spawn_file_actions_addchdir_np(&actions, directory.path))
        }
        #else
        try check(posix_spawn_file_actions_addchdir_np(&actions, directory.path))
        #endif
        try check(posix_spawn_file_actions_addopen(&actions, STDIN_FILENO, "/dev/null", O_RDONLY, 0))
        try check(posix_spawn_file_actions_adddup2(&actions, out.fileHandleForWriting.fileDescriptor, STDOUT_FILENO))
        try check(posix_spawn_file_actions_adddup2(&actions, err.fileHandleForWriting.fileDescriptor, STDERR_FILENO))

        var attributes: posix_spawnattr_t?
        try check(posix_spawnattr_init(&attributes))
        defer { posix_spawnattr_destroy(&attributes) }
        var mask = sigset_t()
        try check(posix_spawnattr_setsigmask(&attributes, &mask))
        let flags = POSIX_SPAWN_CLOEXEC_DEFAULT | POSIX_SPAWN_SETSIGMASK | POSIX_SPAWN_SETPGROUP
        try check(posix_spawnattr_setflags(&attributes, Int16(flags)))

        var argv = command.map { strdup($0) }
        var envp = entries.map { strdup($0) }
        defer {
            for arg in argv { free(arg) }
            for entry in envp { free(entry) }
        }
        guard !argv.contains(nil), !envp.contains(nil) else { throw POSIXError(.ENOMEM) }
        argv.append(nil)
        envp.append(nil)
        var pid: pid_t = 0
        try check(posix_spawn(&pid, executable.path, &actions, &attributes, &argv, &envp))
        return pid
    }
}

/// All mutable state, including child reaping, timeout signals and continuation
/// delivery, is confined to this invocation's serial queue.
private final class CommandCapture: @unchecked Sendable {
    private final class Stream {
        let source: DispatchSourceRead
        let limit: Int
        var data = Data()
        var truncated = false

        init(_ reader: FileHandle, limit: Int, queue: DispatchQueue) {
            self.limit = max(0, limit)
            source = DispatchSource.makeReadSource(fileDescriptor: reader.fileDescriptor, queue: queue)
            source.setCancelHandler { try? reader.close() }
        }

        // Read one bounded chunk per event so a busy writer cannot starve the
        // other stream or the deadline. Keep draining after reaching the cap.
        func read(into buffer: inout [UInt8]) {
            let count = Darwin.read(Int32(source.handle), &buffer, buffer.count)
            if count > 0 {
                let kept = min(count, limit - data.count)
                if kept > 0 { data.append(contentsOf: buffer.prefix(kept)) }
                if kept < count { truncated = true }
            } else if count == 0 || (errno != EAGAIN && errno != EINTR) {
                if count < 0 { truncated = true }
                source.cancel()
            }
        }
    }

    // Queue even an early cancellation behind handler installation.
    private let queue = DispatchQueue(label: "XQCore.CommandCapture", attributes: .initiallyInactive)
    private let pid: pid_t
    private let exitMonitor: DispatchSourceProcess
    private let out: Stream
    private let err: Stream
    private var buffer = [UInt8](repeating: 0, count: 64 * 1024)
    private var exitCode: Int32?
    private var timedOut = false
    private var continuation: CheckedContinuation<CommandResult, Never>?

    init(pid: pid_t, stdout: FileHandle, stderr: FileHandle, stdoutLimit: Int, stderrLimit: Int) {
        self.pid = pid
        exitMonitor = DispatchSource.makeProcessSource(identifier: pid, eventMask: .exit, queue: queue)
        out = Stream(stdout, limit: stdoutLimit, queue: queue)
        err = Stream(stderr, limit: stderrLimit, queue: queue)
    }

    func cancel() {
        queue.async { [self] in timeOut() }
    }

    func result(timeout: TimeInterval) async -> CommandResult {
        await withCheckedContinuation { continuation in
            self.continuation = continuation
            start(timeout: timeout)
            queue.activate()
        }
    }

    private func start(timeout: TimeInterval) {
        out.source.setEventHandler { [self] in
            out.read(into: &buffer)
            finishIfReady()
        }
        err.source.setEventHandler { [self] in
            err.read(into: &buffer)
            finishIfReady()
        }
        exitMonitor.setEventHandler { [self] in
            var info = siginfo_t()
            while waitid(P_PID, id_t(pid), &info, WEXITED) == -1 && errno == EINTR {}
            exitCode = info.si_pid == pid ? info.si_status : -1
            exitMonitor.cancel()
            finishIfReady()
        }
        out.source.activate()
        err.source.activate()
        exitMonitor.activate()
        if timeout > 0 {
            queue.asyncAfter(deadline: .now() + timeout) { [weak self] in self?.timeOut() }
        }
    }

    private func finishIfReady() {
        if exitCode != nil && out.source.isCancelled && err.source.isCancelled {
            finish()
        }
    }

    private func timeOut() {
        guard continuation != nil, !timedOut else { return }
        // An independent worker might still hold the pipe open after xq exits.
        // Never wait for its EOF, and signal only our unreaped, direct child.
        timedOut = true
        out.source.cancel()
        err.source.cancel()
        guard exitCode == nil else { finish(); return }
        kill(pid, SIGTERM)
        queue.asyncAfter(deadline: .now() + .milliseconds(200)) { [weak self] in
            guard let self, self.exitCode == nil else { return }
            kill(self.pid, SIGKILL)
            // Bound the caller's wait even if reaping takes longer.
            self.finish()
        }
    }

    private func finish() {
        continuation?.resume(returning: CommandResult(
            exitCode: exitCode ?? -1, stdout: out.data, stderr: err.data,
            truncated: out.truncated || err.truncated, timedOut: timedOut))
        continuation = nil
    }
}
