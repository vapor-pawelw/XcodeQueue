import Foundation

extension Job {
    /// The text agents and the CLI address this job by: exactly the `id` the
    /// active `xq` returned. Current xq returns `job-N`; an older or custom xq
    /// may return an opaque id. It is what logs, cancel, and copy use, so it is
    /// never rebuilt from `sequence`.
    public var reference: String { id }

    /// The admission order as a human number (`#7`), for display only and never
    /// a command argument. Nil when xq reported no sequence.
    public var sequenceLabel: String? { sequence > 0 ? "#\(sequence)" : nil }

    /// True when the reference is not `job-<sequence>` (an older xq), so the
    /// human sequence adds information and is shown beside it.
    public var showsSequence: Bool { sequence > 0 && id != "job-\(sequence)" }

    /// The program remains visible even when the submitter provided a title.
    public var title: JobTitle { JobTitle(argv: argv) }

    public var hasBranch: Bool { !branch.isEmpty }

    /// Always keep the authoritative ref separate from a friendly label.
    public var gitBranch: String { hasBranch ? branch : "Detached HEAD" }
    public var branchLabel: String { hasBranch ? (branchAlias ?? branch) : gitBranch }

    /// The list and the detail share this hierarchy. In grouped history the
    /// branch already labels the section, leaving more room for the command.
    public func heading(inBranchGroup: Bool = false) -> JobTitle {
        if inBranchGroup {
            if let submittedTitle { return JobTitle(headline: submittedTitle, detail: title.headline) }
            return title
        }
        if let submittedTitle { return JobTitle(headline: submittedTitle, detail: branchLabel) }
        return JobTitle(headline: branchLabel, detail: title.headline)
    }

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
    public static func sidebarTiming(for job: Job, fetchedAt: Date, now: Date) -> String {
        if let run = runSeconds(of: job, fetchedAt: fetchedAt, now: now) { return duration(run) }
        return queueTiming(for: job, fetchedAt: fetchedAt, now: now)
    }

    public static func queueTiming(for job: Job, fetchedAt: Date, now: Date) -> String {
        let wait = duration(queueSeconds(of: job, fetchedAt: fetchedAt, now: now))
        return job.phase == .queued ? "Waiting \(wait)" : "Waited \(wait)"
    }

    /// Distinguish a live clock from the final runtime. For jobs that
    /// started immediately, keep the short summary focused on the run.
    public static func detailTiming(for job: Job, fetchedAt: Date, now: Date) -> String {
        let run = runSeconds(of: job, fetchedAt: fetchedAt, now: now)
        var parts: [String] = []
        if run == nil || job.queueSeconds >= 1 {
            parts.append(queueTiming(for: job, fetchedAt: fetchedAt, now: now))
        }
        if let run {
            let finished = job.isTerminal || job.phase == .restoring || job.exitedAt != nil
            parts.append((finished ? "Ran " : "Elapsed ") + duration(run))
        }
        if let code = job.exitCode, code != 0 { parts.append("Exit \(code)") }
        return parts.joined(separator: " · ")
    }

    /// Spoken summary of a job row: reference and state first, then what it is.
    public static func accessibilityLabel(for job: Job, timing: String) -> String {
        let number = job.showsSequence ? ", queue number \(job.sequence)" : ""
        let head = "\(job.reference)\(number), \(label(for: job.state))"
        let command = job.title
        var parts = [head]
        if let title = job.submittedTitle { parts.append(title) }
        if job.branchLabel != job.gitBranch { parts.append(job.branchLabel) }
        parts.append(command.headline)
        if let detail = command.detail { parts.append(detail) }
        parts.append(job.hasBranch ? "branch \(job.branch)" : "detached HEAD")
        if let purpose = job.purpose { parts.append(purpose) }
        if let input = job.inputLabel { parts.append(input) }
        parts.append("commit \(job.shortCommit)")
        if !timing.isEmpty { parts.append(timing) }
        if let note = job.completionNote { parts.append(note) }
        return parts.joined(separator: ", ")
    }
}
