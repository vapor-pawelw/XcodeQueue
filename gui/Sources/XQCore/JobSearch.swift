import Foundation

/// A window-local projection. The queue still owns the selection and job order.
public struct JobSearch: Equatable, Sendable {
    public var text: String
    public var unsuccessfulOnly: Bool

    public init(text: String = "", unsuccessfulOnly: Bool = false) {
        self.text = text
        self.unsuccessfulOnly = unsuccessfulOnly
    }

    public struct Results: Sendable {
        public let active: [Job]
        public let queued: [Job]
        public let history: [Job]
        public let isFiltering: Bool
        public let firstMatchID: String?

        /// A hidden selection stays open in the detail, but isn't a copy target in the list.
        public func visibleSelection(_ id: String?) -> String? {
            guard isFiltering, let id else { return id }
            return [active, queued, history].contains { $0.contains { $0.id == id } } ? id : nil
        }
    }

    /// Prepare immutable submission fields once, off the UI actor. Phase and
    /// timing changes don't invalidate the index or affect live filtering.
    public struct Index: Sendable {
        private struct Key: Hashable, Sendable {
            let id, branch, commit: String
            let argv: [String]

            init(_ job: Job) {
                id = job.reference
                branch = job.branchLabel
                commit = job.commit
                argv = job.argv
            }

            var searchableText: String {
                let title = JobTitle(argv: argv)
                return normalize(([id, branch, commit, title.headline, title.detail ?? ""] + argv).joined(separator: "\n"))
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
        let filtering = unsuccessfulOnly || !terms.isEmpty
        func matches(_ job: Job) -> Bool {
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
