import Foundation
import Testing
@testable import XQCore

@Suite struct LogSearchTests {
    @Test func displayStripsCompleteTerminalStylingWithoutDiscardingDiagnostics() {
        let raw = "🧱 \u{1B}[1;31mERR\u{1B}[0mor: failed\r\n\u{1B}[38:5:9mwarning:\u{1B}[m details"
        let text = LogText.displayed(raw)
        #expect(text == "🧱 ERRor: failed\r\nwarning: details")
        #expect(LogSearch("error:", in: text).count == 1)
        #expect(LogSearch("WARNING:", in: text).count == 1)
        let incomplete = "warning: a\u{1B}[31\nerror: b"
        #expect(LogText.displayed(incomplete) == incomplete)
    }

    @Test func findsLiteralOccurrencesInUTF16OrderAndWrapsBothWays() throws {
        let text = "👩🏽‍💻 [Test].* [TEST].*\nŻółć [test].*"
        var find = LogSearch("[test].*", in: text)
        #expect(find.count == 3)
        #expect(find.position == 1)
        #expect(find.current == (text as NSString).range(of: "[Test].*"))
        find.move(backwards: true)
        #expect(find.position == 3)
        #expect((text as NSString).substring(with: try #require(find.current)) == "[test].*")
        find.move()
        #expect(find.position == 1)
        find.move()
        #expect(find.position == 2)
        #expect((text as NSString).substring(with: try #require(find.current)) == "[TEST].*")
        #expect(LogSearch("żółć", in: text).count == 1)
    }

    @Test func noQueryAndNoMatchesHaveNoNavigationOrSelection() {
        for (term, text) in [("", "AB"), ("AB", ""), ("missing", "AB"), ("aaa", "aa")] {
            var search = LogSearch(term, in: text)
            search.move()
            search.move(backwards: true)
            #expect(search.count == 0)
            #expect(search.current == nil)
            #expect(search.position == nil)
        }
        var single = LogSearch("aa", in: "aaa")
        single.move()
        #expect(single.current == NSRange(location: 0, length: 2))
        #expect(single.position == 1 && single.count == 1)
    }

    @Test func matchesAndSelectionsFollowTheirLinesWhenTheTailRolls() throws {
        let old = "gone\n👋 error: abc\nkeep\nerror: second\n"
        let new = "👋 error: abc\nkeep\nerror: second\nnext\n"
        let range = (old as NSString).range(of: "abc\nkeep")
        #expect(LogText.retained(range, from: old, in: new) == (new as NSString).range(of: "abc\nkeep"))
        #expect(LogText.retained(NSRange(location: 0, length: 4), from: old, in: new) == nil)
        #expect(LogText.retained(NSRange(location: NSNotFound, length: 1), from: old, in: new) == nil)
        var search = LogSearch("error:", in: old)
        search.move()
        let retained = LogText.retained(try #require(search.current), from: old, in: new)
        let refreshed = LogSearch("error:", in: new, retaining: retained)
        #expect(refreshed.position == 2)
        #expect(refreshed.current == (new as NSString).range(of: "error:", options: .backwards))
    }

    @Test func denseMegabyteTailBoundsTheIndexWithoutMakingLaterMatchesUnreachable() {
        let large = String(repeating: "a", count: 1 << 20) + "warning: End"
        var search = LogSearch("a", in: large)
        #expect(search.count == LogSearch.indexLimit && search.hasMore)
        #expect(search.position == nil)
        search.move(backwards: true)
        #expect(search.current == (large as NSString).range(of: "a", options: .backwards))
        search.move()
        #expect(search.current == NSRange(location: 0, length: 1))
        for _ in 0...LogSearch.indexLimit { search.move() }
        #expect(search.current == NSRange(location: LogSearch.indexLimit + 1, length: 1))
        let updated = LogSearch("a", in: large + "\n", retaining: search.current)
        #expect(updated.current == search.current)
        #expect(LogSearch("warning:", in: large).current?.location == 1 << 20)
    }

    @Test func longPastedTermsRetainCorrectOffsetsInAsciiAndUnicodeLogs() {
        let token = String(repeating: "A", count: 100) + "z"
        let prefix = String(repeating: "a", count: 65_536)
        for header in ["", "🧱 build\n"] {
            let text = header + prefix + token.lowercased() + " " + token
            var search = LogSearch(token, in: text)
            #expect(search.count == 2)
            #expect(search.current?.location == (header + prefix).utf16.count)
            search.move(backwards: true)
            #expect(search.current == (text as NSString).range(of: token, options: .backwards))
        }
    }
}
