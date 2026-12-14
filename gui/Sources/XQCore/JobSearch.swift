import Foundation

/// A window-local projection. The queue still owns the selection and job order.
public struct JobSearch: Equatable, Sendable {
    public var text: String
    public var unsuccessfulOnly: Bool
    /// Exact Git name, including an empty string for detached checkouts.
    /// nil means all branches. Never filter or group by an agent's alias.
    public var branch: String?

    public init(text: String = "", unsuccessfulOnly: Bool = false, branch: String? = nil) {
        self.text = text
        self.unsuccessfulOnly = unsuccessfulOnly
        self.branch = branch
    }

    public struct Results: Sendable {
        public let active: [Job]
        public let queued: [Job]
        public let history: [Job]
        public let isFiltering: Bool
        public let firstMatchID: String?

        /// Preserve newest-first order both between groups and within each
        /// group. This projection never visits the active or waiting jobs.
        public var historyByBranch: [HistoryGroup] {
            let jobs = Dictionary(grouping: history, by: \.branch)
            return branches(newestFirst: history).map { branch in
                HistoryGroup(id: branch.id, label: branch.label, jobs: jobs[branch.id] ?? [])
            }
        }

        /// A hidden selection stays open in the detail, but isn't a copy target in the list.
        public func visibleSelection(_ id: String?) -> String? {
            guard isFiltering, let id else { return id }
            return [active, queued, history].contains { $0.contains { $0.id == id } } ? id : nil
        }
    }

    public struct HistoryGroup: Identifiable, Sendable {
        public let id: String
        public let label: String
        public let jobs: [Job]
    }

    public struct Branch: Identifiable, Sendable {
        public let id: String
        public let label: String
    }

    /// The branch menu reflects the entire queue, independent of filters.
    /// The row menu can still select any older branch directly.
    public static func recentBranches(in jobs: [Job], limit: Int = 8) -> [Branch] {
        branches(newestFirst: jobs.reversed(), limit: limit)
    }

    /// The newest supplied label survives a later title-free submission.
    /// Keep a distinct Git name for every ambiguous or conflicting alias.
    private static func branches(newestFirst: some Sequence<Job>, limit: Int = .max) -> [Branch] {
        guard limit > 0 else { return [] }
        var names: [String] = []
        var seen = Set<String>()
        var aliases: [String: String] = [:]
        for job in newestFirst {
            let ref = job.branch
            if !seen.contains(ref) {
                guard names.count < limit else { continue }
                seen.insert(ref)
                names.append(ref)
            }
            if !ref.isEmpty, let label = job.branchAlias, aliases[ref] == nil {
                aliases[ref] = label
                if aliases.count == limit { break }
            }
        }
        let counts = Dictionary(aliases.values.map { ($0, 1) }, uniquingKeysWith: +)
        return names.map { ref in
            if let alias = aliases[ref], counts[alias] == 1, !seen.contains(alias), alias != "Detached HEAD" {
                return Branch(id: ref, label: alias)
            }
            return Branch(id: ref, label: ref.isEmpty ? "Detached HEAD" : ref)
        }
    }

    /// Prepare immutable submission fields once, off the UI actor. Phase and
    /// timing changes don't invalidate the index or affect live filtering.
    public struct Index: Sendable {
        private struct Key: Hashable, Sendable {
            let id, branch, commit: String
            let submittedTitle, branchAlias, purpose: String?
            let argv: [String]

            init(_ job: Job) {
                id = job.reference
                branch = job.gitBranch
                submittedTitle = job.submittedTitle
                branchAlias = job.branchAlias
                purpose = job.purpose
                commit = job.commit
                argv = job.argv
            }

            var searchableText: String {
                let title = JobTitle(argv: argv)
                let labels = [submittedTitle, branchAlias, purpose, title.detail].compactMap { $0 }
                return normalize(([id, branch, commit, title.headline] + labels + argv).joined(separator: "\n"))
            }
        }

        private var entries: [Key: String] = [:]
        public init() {}

        public func updating(with jobs: [Job]) async -> Self {
            var updated = Self()
            updated.entries.reserveCapacity(jobs.count)
            for job in jobs {
                guard !Task.isCancelled else { return self }
                let key = Key(job)
                updated.entries[key] = entries[key] ?? key.searchableText
            }
            return updated
        }

        fileprivate func text(for job: Job) -> String {
            let key = Key(job)
            return entries[key] ?? key.searchableText
        }
    }

    public func results(active: [Job], queued: [Job], history: [Job], index: Index = Index()) -> Results {
        let terms = text.split(whereSeparator: \.isWhitespace).map(Term.init)
        let filtering = unsuccessfulOnly || branch != nil || !terms.isEmpty
        func matches(_ job: Job) -> Bool {
            if let branch, job.branch != branch { return false }
            if unsuccessfulOnly {
                switch job.outcome {
                case .failed, .timedOut, .cancelled: break
                default: return false
                }
            }
            var document: String?
            for term in terms {
                switch term {
                case .reference(let id):
                    if job.reference.lowercased() != id { return false }
                case .sequence(let label):
                    if job.sequenceLabel != label { return false }
                case .substring(let word):
                    if document == nil { document = index.text(for: job) }
                    if document?.range(of: word, options: .literal) == nil { return false }
                }
            }
            return true
        }

        // Keep every active builder in sight. Return in the search field only
        // opens a real match, even if an unrelated build is pinned above it.
        let waiting = filtering ? queued.filter(matches) : queued
        let finished = filtering ? history.filter(matches) : history
        let first = active.first(where: matches) ?? waiting.first ?? finished.first
        return Results(active: active, queued: waiting, history: finished,
                       isFiltering: filtering, firstMatchID: first?.id)
    }

    private enum Term {
        case reference(String), sequence(String), substring(String)

        init(_ value: Substring) {
            let term = value.lowercased()
            // Pasting job-1 must never select job-10, even in newest-first history.
            if term.hasPrefix("job-"), term.count > 4, term.dropFirst(4).allSatisfy(\.isNumber) {
                self = .reference(term)
            } else if term.hasPrefix("#"), term.count > 1, term.dropFirst().allSatisfy(\.isNumber) {
                self = .sequence(term)
            } else {
                self = .substring(normalize(term))
            }
        }
    }

    private static func normalize(_ text: String) -> String {
        text.folding(options: [.caseInsensitive, .diacriticInsensitive], locale: nil)
    }
}
