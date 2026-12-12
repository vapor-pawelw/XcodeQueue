import Foundation

public enum LogText {
    /// Remove only complete terminal styling sequences. Never interpret escape
    /// sequences as instructions to erase, hide or overwrite captured output.
    public static func displayed(_ raw: String) -> String {
        guard raw.utf8.contains(0x1B) else { return raw }
        return raw.replacingOccurrences(of: #"\x1B\[[0-9;:]*m"#, with: "", options: .regularExpression)
    }

    /// A growing tail can lose its first few lines. Keep a selection attached
    /// to its original line(s), or drop it if that context has left the tail.
    public static func retained(_ range: NSRange, from old: String, in new: String) -> NSRange? {
        let before = old as NSString, after = new as NSString
        guard range.location != NSNotFound, range.location >= 0, range.length > 0,
              range.location <= before.length, range.length <= before.length - range.location else { return nil }
        let line = before.lineRange(for: range)
        let available = NSRange(location: 0, length: min(line.upperBound, after.length))
        let found = after.range(of: before.substring(with: line), options: [.literal, .backwards], range: available)
        guard found.location != NSNotFound, after.lineRange(for: found).location == found.location else { return nil }
        return NSRange(location: found.location + range.location - line.location, length: range.length)
    }
}

/// Literal, case-insensitive Find in one displayed CLI tail. Ranges are UTF-16
/// offsets so AppKit can select the exact text even after emoji or non-ASCII IDs.
public struct LogSearch: Sendable {
    static let indexLimit = 1_000
    private let length: Int
    private let find: @Sendable (Range<Int>, Bool) -> NSRange?
    private var matches: [NSRange] = []
    public private(set) var hasMore = false
    public private(set) var current: NSRange?

    public var count: Int { matches.count }
    public var position: Int? {
        guard !hasMore, let current, let index = matches.firstIndex(of: current) else { return nil }
        return index + 1
    }

    public init(_ query: String = "", in text: String = "", retaining previous: NSRange? = nil) {
        length = text.utf16.count
        // Avoid rescanning long common prefixes for a pasted literal in a
        // repetitive log. Only ASCII has identical byte and UTF-16 offsets.
        if query.utf8.count >= 32, query.utf8.allSatisfy({ $0 < 128 }), text.utf8.allSatisfy({ $0 < 128 }) {
            let bytes = Data(text.lowercased().utf8), pattern = Data(query.lowercased().utf8)
            find = { span, backwards in
                bytes.range(of: pattern, options: backwards ? .backwards : [], in: span).map(NSRange.init)
            }
        } else {
            find = { span, backwards in
                let options: NSString.CompareOptions = backwards ? [.backwards, .caseInsensitive] : .caseInsensitive
                let range = (text as NSString).range(of: query, options: options, range: NSRange(span))
                return range.location == NSNotFound || range.length == 0 ? nil : range
            }
        }
        guard !query.isEmpty else { return }
        var start = 0
        while start < length, let range = find(start..<length, false) {
            if matches.count == Self.indexLimit { hasMore = true; break }
            matches.append(range)
            start = range.upperBound
        }
        current = matches.first
        if let previous, previous.location >= 0, previous.location < length, previous.length > 0,
           previous.length <= length - previous.location, let span = Range(previous),
           matches.contains(previous) || (hasMore && find(span, false) == previous) {
            current = previous
        }
    }

    public mutating func move(backwards: Bool = false) {
        guard let current else { return }
        if let position {
            self.current = matches[(position - 1 + (backwards ? count - 1 : 1)) % count]
            return
        }

        // A very common search (e.g. a space in a megabyte of output) shouldn't
        // allocate a range per character. Keep every occurrence reachable.
        let remainder = backwards ? 0..<current.location : current.upperBound..<length
        self.current = find(remainder, backwards) ?? find(0..<length, backwards)
    }
}
