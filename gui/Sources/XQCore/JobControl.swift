import Foundation

/// Retain the identity shown to the user across polls and confirmation.
/// Older clients have no token, so also compare immutable admission fields.
struct JobAdmission: Equatable, Sendable {
    let id: String
    let token: String?
    private let sequence: UInt64
    private let admittedAt: Date
    private let sourcePath: String
    private let commit: String

    init(_ job: Job) {
        id = job.reference
        token = job.controlToken
        sequence = job.sequence
        admittedAt = job.admittedAt
        sourcePath = job.sourcePath
        commit = job.commit
    }

    func matches(_ job: Job) -> Bool {
        // Completed history omits tokens and is never actionable.
        job.reference == id && job.sequence == sequence && job.admittedAt == admittedAt
            && job.sourcePath == sourcePath && job.commit == commit
            && (job.isTerminal || job.controlToken == token)
    }
}

/// A marker alone can be an empty .git that Git skips, or a worktree
/// file whose unchanged contents now lead to another shared repository.
struct DispatchWorktree: Equatable, Sendable {
    let selection: SetupWorktree
    let root: Directory
    private let common: Directory

    struct Directory: Equatable, Sendable {
        let path: String
        private let device: UInt64
        private let inode: UInt64

        init?(_ raw: Substring) {
            guard raw.hasPrefix("/"), !raw.utf8.contains(0) else { return nil }
            let url = URL(fileURLWithPath: String(raw), isDirectory: true).resolvingSymlinksInPath()
            guard let attributes = try? FileManager.default.attributesOfItem(atPath: url.path),
                  attributes[.type] as? FileAttributeType == .typeDirectory,
                  let device = attributes[.systemNumber] as? NSNumber,
                  let inode = attributes[.systemFileNumber] as? NSNumber else { return nil }
            path = url.path
            self.device = device.uint64Value
            self.inode = inode.uint64Value
        }
    }

    /// Ask Git for both locations in one read. Keep repository overrides
    /// out of discovery just as xq does, including when launched from a hook.
    #if compiler(>=6.2)
    @concurrent
    #endif
    static func resolve(_ selection: SetupWorktree?) async -> Self? {
        guard let selection, let identity = await discover(selection, from: selection.scope.root) else { return nil }
        // When Git skips a nested marker, launch from the actual root.
        // A core.worktree override can point at a different repository.
        if identity.root.path != selection.scope.root,
           await discover(selection, from: identity.root.path) != identity { return nil }
        return identity
    }

    private static func discover(_ selection: SetupWorktree, from directory: String) async -> Self? {
        guard !Task.isCancelled else { return nil }
        var env = ProcessInfo.processInfo.environment
        for key in ["GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_IMPLICIT_WORK_TREE", "GIT_CONFIG",
                    "GIT_INDEX_FILE", "GIT_PREFIX", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES",
                    "GIT_SHALLOW_FILE", "GIT_GRAFT_FILE"] { env[key] = nil }
        env["GIT_NO_LAZY_FETCH"] = "1"
        let runner = ProcessCommandRunner(captureLimit: 16 * 1024, environment: env)
        guard let result = try? await runner.run(
            executable: URL(fileURLWithPath: "/usr/bin/git", isDirectory: false),
            arguments: ["--no-optional-locks", "--no-replace-objects", "rev-parse", "--path-format=absolute",
                        "--show-toplevel", "--git-common-dir"],
            workingDirectory: URL(fileURLWithPath: directory, isDirectory: true), timeout: 5),
              result.exitCode == 0, !result.timedOut, !result.truncated,
              let output = String(data: result.stdout, encoding: .utf8) else { return nil }
        // Ambiguous paths (including embedded newlines) cannot authorize a command.
        let lines = output.split(separator: "\n", omittingEmptySubsequences: false)
        guard lines.count == 3, lines[2].isEmpty,
              let root = Directory(lines[0]), let common = Directory(lines[1]) else { return nil }
        return Self(selection: selection, root: root, common: common)
    }
}

extension XQClient {
    /// Keep a link retargeted while status is running from pairing the old
    /// response with a new worktree. A failed read leaves controls disabled.
    #if compiler(>=6.2)
    @concurrent
    #endif
    func queueWithWorktree(history: inout History) async throws -> (QueueStatus, SetupWorktree?, DispatchWorktree?) {
        let worktree = SetupWorktree(repository.path)
        let dispatch = await DispatchWorktree.resolve(worktree)
        try Task.checkCancellation()
        let client = worktree.map { rooted(at: dispatch?.root.path ?? $0.scope.root) } ?? self
        let status = try await client.queueStatus(history: &history)
        try Task.checkCancellation()
        let verified = await DispatchWorktree.resolve(worktree)
        try Task.checkCancellation()
        guard dispatch == verified, SetupWorktree(repository.path) == worktree else { throw XQError.worktreeChanged }
        return (status, worktree, dispatch)
    }

    /// Recheck the logical selection after any asynchronous discovery.
    func forControl(in worktree: SetupWorktree, root: String? = nil) throws -> XQClient {
        guard SetupWorktree(repository.path) == worktree else { throw XQError.worktreeChanged }
        return rooted(at: root ?? worktree.scope.root)
    }

    func forDispatch(in worktree: DispatchWorktree) async throws -> XQClient {
        guard await DispatchWorktree.resolve(worktree.selection) == worktree else { throw XQError.worktreeChanged }
        return try forControl(in: worktree.selection, root: worktree.root.path)
    }

    private func rooted(at path: String) -> XQClient {
        var client = self
        client.repository = URL(fileURLWithPath: path, isDirectory: true)
        return client
    }
}
