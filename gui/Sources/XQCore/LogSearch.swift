import Foundation

public enum LogDepth: Int, CaseIterable, Sendable {
    case standard = 200
    case expanded = 2_000
    case maximum = 10_000
}

public enum LogText {
    /// Remove only complete terminal styling sequences. Never interpret escape
    /// sequences as instructions to erase, hide or overwrite captured output.
    public static func displayed(_ raw: String) -> String {
        guard raw.utf8.contains(0x1B) else { return raw }
        return raw.replacingOccurrences(of: #"\x1B\[[0-9;:]*m"#, with: "", options: .regularExpression)
    }

    /// The CLI drops leading lines and appends output. Align the longest
    /// surviving block, since the selected line alone can occur many times.
    public static func retained(_ range: NSRange, from old: String, in new: String,
                                depthChanged: Bool = false) -> NSRange? {
        guard range.location != NSNotFound, range.location >= 0, range.length > 0, !new.isEmpty else { return nil }
        let length = old.utf16.count
        guard range.location <= length, range.length <= length - range.location else { return nil }
        // An explicit change can prepend earlier lines. Check the suffix
        // before the prefix so repeated identical lines keep their position.
        if depthChanged {
            let shift = new.utf16.count - length
            let longer = shift >= 0 ? new : old
            let shorter = shift >= 0 ? old : new
            if longer.utf8.reversed().starts(with: shorter.utf8.reversed()) {
                guard range.location + shift >= 0 else { return nil }
                return NSRange(location: range.location + shift, length: range.length)
            }
        }
        if new.utf8.starts(with: old.utf8) { return range }

        // A read may end inside a UTF-8 scalar or an ANSI colour sequence.
        // Once the next read completes it, only the end of that line changes.
        // Don't keep a selection that includes those unstable characters.
        var before = Array(old.utf16)
        if before.last == 0xFFFD || before.last == 0x1B {
            before.removeLast()
        } else {
            var start = before.count
            while start > 0, (0x30...0x3B).contains(before[start - 1]) { start -= 1 }
            if start >= 2, before[start - 2] == 0x1B, before[start - 1] == 0x5B {
                before.removeSubrange((start - 2)...)
            }
        }
        guard range.upperBound <= before.count else { return nil }
        // A deeper tail can contain both earlier context and lines written
        // while the request was in flight. Locate the whole old block, not
        // just the selected diagnostic, which might occur in the new context.
        if depthChanged, new.utf16.count > before.count {
            let block = PrefixMatcher(before)
            let units = Array(new.utf16)
            var matched = 0
            for index in units.indices {
                matched = block.advance(matched, with: units[index])
                if matched == before.count {
                    let start = index + 1 - matched
                    if start == 0 || units[start - 1] == 0x0A {
                        return NSRange(location: range.location + start, length: range.length)
                    }
                }
            }
        }
        let prefix = PrefixMatcher(Array(new.utf16.prefix(before.count)))
        var overlap = 0
        for unit in before { overlap = prefix.advance(overlap, with: unit) }
        // A shorter suffix may start on a line boundary even if the longest
        // one starts inside a line.
        while overlap > 0, overlap < before.count, before[before.count - overlap - 1] != 0x0A {
            overlap = prefix.fallback[overlap - 1]
        }
        let dropped = before.count - overlap
        guard range.location >= dropped else { return nil }
        return NSRange(location: range.location - dropped, length: range.length)
    }
}

/// Knuth–Morris–Pratt keeps both tail alignment and literal Find linear even
/// when a long pasted query almost matches at every position in a build log.
private struct PrefixMatcher {
    let units: [UInt16]
    private(set) var fallback: [Int]

    init(_ units: [UInt16]) {
        self.units = units
        fallback = Array(repeating: 0, count: units.count)
        for i in units.indices.dropFirst() {
            fallback[i] = advance(fallback[i - 1], with: units[i])
        }
    }

    func advance(_ matched: Int, with unit: UInt16) -> Int {
        var n = matched
        while n > 0, n == units.count || units[n] != unit { n = fallback[n - 1] }
        return units[n] == unit ? n + 1 : 0
    }
}

/// Case folding can change the number of UTF-16 units (e.g. ß → ss).
/// Only whole characters can start or end a match in the original text.
private func foldedUnits(of text: String, visit: (UInt16, Int?, Int?) -> Void) {
    var offset = 0
    var cache: [Character: [UInt16]] = [:]
    let bytes = text.utf8
    var i = bytes.startIndex
    while i < bytes.endIndex {
        let byte = bytes[i]
        let next = bytes.index(after: i)
        // The next scalar could be a combining mark on this ASCII letter.
        // Handle LF directly even inside a CRLF pair.
        if byte < 128, byte == 0x0A || next == bytes.endIndex || bytes[next] < 128 {
            let uppercase = (UInt8(ascii: "A")...UInt8(ascii: "Z")).contains(byte)
            visit(UInt16(uppercase ? byte + 32 : byte), offset, offset + 1)
            offset += 1
            i = next
            continue
        }
        let character = text[i]
        i = text.index(after: i)
        let end = offset + character.utf16.count
        let units: [UInt16]
        if let cached = cache[character] {
            units = cached
        } else {
            let folded = String(character).folding(options: .caseInsensitive, locale: nil)
            units = Array(folded.precomposedStringWithCanonicalMapping.utf16)
            // Reuse common glyphs without building a dictionary of the entire log.
            if cache.count < 256 { cache[character] = units }
        }
        for j in units.indices {
            visit(units[j], j == 0 ? offset : nil, j + 1 == units.count ? end : nil)
        }
        offset = end
    }
}

/// One bit per UTF-16 offset, even if a megabyte of output matches at every
/// character. Scanning the set bits visits the same matches in either order.
private struct Offsets: Sendable {
    private var words: [UInt64]

    init(length: Int = 0) {
        words = Array(repeating: 0, count: (length + 63) / 64)
    }

    mutating func insert(_ offset: Int) {
        words[offset / 64] |= 1 << (offset % 64)
    }

    func next(from offset: Int) -> Int? {
        var i = offset / 64
        guard i < words.count else { return nil }
        var word = words[i] & (UInt64.max << (offset % 64))
        while word == 0 {
            i += 1
            guard i < words.count else { return nil }
            word = words[i]
        }
        return 64 * i + word.trailingZeroBitCount
    }

    func previous(before offset: Int) -> Int? {
        guard offset > 0 else { return nil }
        var i = (offset - 1) / 64
        var word = words[i] & (UInt64.max >> (63 - (offset - 1) % 64))
        while word == 0 {
            guard i > 0 else { return nil }
            i -= 1
            word = words[i]
        }
        return 64 * i + 63 - word.leadingZeroBitCount
    }
}

/// Literal, case-insensitive Find in one displayed CLI tail. Ranges are UTF-16
/// offsets so AppKit can select the exact text even after emoji or non-ASCII IDs.
public struct LogSearch: Sendable {
    // Keep the compact count label. Navigation includes every indexed match.
    static let indexLimit = 1_000
    private var starts = Offsets()
    private var ends = Offsets()
    private var total = 0
    private var index = 0
    private var last: NSRange?
    public private(set) var current: NSRange?

    public var hasMore: Bool { total > Self.indexLimit }
    public var count: Int { min(total, Self.indexLimit) }
    public var position: Int? { total == 0 || hasMore ? nil : index + 1 }

    public init(_ query: String = "", in text: String = "", retaining previous: NSRange? = nil) {
        guard !query.isEmpty, !text.isEmpty else { return }
        var units: [UInt16] = []
        foldedUnits(of: query) { unit, _, _ in units.append(unit) }
        guard !units.isEmpty else { return }
        let pattern = PrefixMatcher(units)
        let length = text.utf16.count
        starts = Offsets(length: length)
        ends = Offsets(length: length)
        // Remember only the most recent query-length window of original
        // offsets. A full match starts at its oldest entry.
        var origins = Array<Int?>(repeating: nil, count: units.count)
        var cursor = 0, matched = 0
        foldedUnits(of: text) { unit, start, end in
            origins[cursor] = start
            cursor += 1
            if cursor == origins.count { cursor = 0 }
            matched = pattern.advance(matched, with: unit)
            guard matched == units.count, let start = origins[cursor], let end else { return }
            matched = 0 // Always choose leftmost, non-overlapping occurrences.
            let range = NSRange(start..<end)
            starts.insert(start)
            ends.insert(end - 1)
            if total == 0 || range == previous {
                current = range
                index = total
            }
            last = range
            total += 1
        }
    }

    public mutating func move(backwards: Bool = false) {
        guard let current, let last else { return }
        let start = backwards
            ? starts.previous(before: current.location) ?? last.location
            : starts.next(from: current.upperBound) ?? starts.next(from: 0)
        guard let start, let end = ends.next(from: start) else { return }
        self.current = NSRange(start...end)
        index = (index + (backwards ? total - 1 : 1)) % total
    }
}
