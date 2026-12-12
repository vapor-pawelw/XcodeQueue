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

extension XQClient {
    /// Keep a link retargeted while status is running from pairing the old
    /// response with a new worktree. A failed read leaves controls disabled.
    #if compiler(>=6.2)
    @concurrent
    #endif
    func queueWithWorktree(history: inout History) async throws -> (QueueStatus, SetupWorktree?) {
        let worktree = SetupWorktree(repository.path)
        let client = worktree.map(rooted) ?? self
        let status = try await client.queueStatus(history: &history)
        try Task.checkCancellation()
        guard SetupWorktree(repository.path) == worktree else { throw XQError.worktreeChanged }
        return (status, worktree)
    }

    /// Check the original logical path before each job or dispatch control.
    /// Launch at the physical root, including for commands without a job token.
    func forControl(in worktree: SetupWorktree) throws -> XQClient {
        guard SetupWorktree(repository.path) == worktree else { throw XQError.worktreeChanged }
        return rooted(at: worktree)
    }

    private func rooted(at worktree: SetupWorktree) -> XQClient {
        var client = self
        client.repository = URL(fileURLWithPath: worktree.scope.root, isDirectory: true)
        return client
    }
}
