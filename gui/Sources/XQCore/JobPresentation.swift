import Foundation

extension Job {
    /// The public `job-N` reference agents and the CLI use. Derived from the
    /// durable admission sequence, so it is the same everywhere. A sequence of
    /// zero (never produced by xq) falls back to the CLI's own identifier.
    public var reference: String { sequence > 0 ? "job-\(sequence)" : id }

    public var title: JobTitle { JobTitle(argv: argv) }

    public var hasBranch: Bool { !branch.isEmpty }

    /// Branch name, or a plain statement that the checkout had none.
    public var branchLabel: String { hasBranch ? branch : "Detached HEAD" }

    /// One line explaining a finished job's result beyond its outcome badge.
    public var completionNote: String? {
        guard isTerminal else { return nil }
        if let message = diagnostic?.message.split(whereSeparator: \.isNewline).first {
            return String(message)
        }
        if let code = exitCode, code != 0 { return "Exit code \(code)" }
        return nil
    }
}

extension Display {
    /// Spoken summary of a job row: reference and state first, then what it is.
    public static func accessibilityLabel(for job: Job, timing: String) -> String {
        var parts = ["\(job.reference), \(label(for: job.state))", job.title.headline]
        if let detail = job.title.detail { parts.append(detail) }
        parts.append(job.hasBranch ? "branch \(job.branch)" : "detached HEAD")
        parts.append("commit \(job.shortCommit)")
        if !timing.isEmpty { parts.append(timing) }
        if let note = job.completionNote { parts.append(note) }
        return parts.joined(separator: ", ")
    }
}
