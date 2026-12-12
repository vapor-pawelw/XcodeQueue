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

    @Test func duplicateDiagnosticsKeepTheirIdentityWhenTheHeaderRollsOut() throws {
        var lines = ["🔨 Starting the building and testing process", "error: same", "keep", "error: same"]
        lines += (5...200).map { "context \($0)" }
        let old = lines.joined(separator: "\n") + "\n"
        let new = (lines.dropFirst() + ["done"]).joined(separator: "\n") + "\n"
        var search = LogSearch("error:", in: old)
        for position in 1...2 {
            let selected = try #require(search.current)
            let retained = try #require(LogText.retained(selected, from: old, in: new))
            let refreshed = LogSearch("error:", in: new, retaining: retained)
            #expect(refreshed.position == position)
            #expect(refreshed.current == NSRange(location: position == 1 ? 0 : 17, length: 6))
            let manual = NSRange(location: selected.location + 7, length: 4)
            let expected = NSRange(location: retained.location + 7, length: 4)
            #expect(LogText.retained(manual, from: old, in: new) == expected)
            search.move()
        }
    }

    @Test func retainingRequiresSurvivingOutputAndAllowsAnUnfinishedLineToGrow() {
        let old = "error: same\r\nkeep\r\nerror: same\r\nin progress"
        let new = "keep\r\nerror: same\r\nin progress…\r\nerror: same\r\n"
        let first = (old as NSString).range(of: "same")
        #expect(LogText.retained(first, from: old, in: new) == nil)
        #expect(LogText.retained(first, from: old, in: "error: same\r\nunrelated\r\n") == nil)
        let surviving = (old as NSString).range(of: "same\r\nin progress")
        let expected = (new as NSString).range(of: "same\r\nin progress")
        #expect(LogText.retained(surviving, from: old, in: new) == expected)
        #expect(LogText.retained(surviving, from: old, in: old + "…") == surviving)
        let partial = NSRange(location: 3, length: 3)
        #expect(LogText.retained(partial, from: "prefix\n", in: "fix\nnext\n") == nil)
        let lastLine = NSRange(location: 7, length: 3)
        let repeated = LogText.retained(lastLine, from: "prefix\nfix\n", in: "fix\nfix\nnext\n")
        #expect(repeated == NSRange(location: 0, length: 3))
    }

    @Test func expandingWhenTheJobAlsoAppendsOutput() throws {
        let old = (1...200).map { i in
            i == 10 || i == 150 ? "error: duplicate\n" : "line \(i)\n"
        }.joined()
        let new = "old context\nerror: duplicate\n" + old + "one new line\n"
        var find = LogSearch("error:", in: old)
        find.move()
        let selected = try #require(find.current)
        let retained = LogText.retained(selected, from: old, in: new, depthChanged: true)
        let result = LogSearch("error:", in: new, retaining: retained)
        #expect(result.position == 3)
        #expect(result.current == (new as NSString).range(of: "error:", options: .backwards))
    }

    @Test(arguments: ["ANSI", "UTF8"])
    func pollingAcrossAPartialSequence(kind: String) throws {
        let prefix = Data("error: duplicate\ncontext\nerror: duplicate\nfinished\nprogress ".utf8)
        let sequence = kind == "ANSI" ? Data("\u{1B}[31mred\u{1B}[0m\n".utf8) : Data("🔧\n".utf8)
        let partial = prefix + sequence.prefix(kind == "ANSI" ? 3 : 2)
        let old = LogText.displayed(String(decoding: partial, as: UTF8.self))
        let new = LogText.displayed(String(decoding: prefix + sequence, as: UTF8.self))
        var find = LogSearch("error:", in: old)
        find.move()
        let selected = try #require(find.current)
        let retained = LogText.retained(selected, from: old, in: new)
        let result = LogSearch("error:", in: new, retaining: retained)
        #expect(result.position == 2)
        let manual = NSRange(location: selected.location + 7, length: 9)
        #expect(LogText.retained(manual, from: old, in: new) == manual)
    }

    @Test func completedEscapePreservesTheSurvivingLinesOnly() {
        let old = "lost\nkeep\nprogress \u{1B}[3"
        let new = "keep\nprogress done"
        let keep = (old as NSString).range(of: "keep")
        let escape = (old as NSString).range(of: "\u{1B}[3")
        #expect(LogText.retained(keep, from: old, in: new) == NSRange(location: 0, length: 4))
        #expect(LogText.retained(escape, from: old, in: new) == nil)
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

    @Test func reverseNavigationRetracesTheSameNonOverlappingMatchesAcrossTheCountLimit() {
        for length in [2_001, 2_003] {
            let text = String(repeating: "a", count: length)
            var search = LogSearch("aa", in: text)
            let expected = Array(stride(from: 0, to: length - 1, by: 2))
            var forward: [Int] = [], backward: [Int] = []
            for _ in expected {
                if let range = search.current { forward.append(range.location) }
                search.move()
            }
            #expect(search.current?.location == 0)
            for _ in expected {
                search.move(backwards: true)
                if let range = search.current { backward.append(range.location) }
            }
            #expect(forward == expected)
            #expect(backward == expected.reversed())
            let overlapping = NSRange(location: length - 2, length: 2)
            #expect(LogSearch("aa", in: text, retaining: overlapping).current?.location == 0)
        }
    }

    @Test func foldedMatchesSelectWholeOriginalCharactersAndCrossIndexWordBoundaries() {
        let prefix = String(repeating: ".", count: 63)
        let text = prefix + "Straße\r\n🔎 " + prefix + "STRASSE e\u{301} É"
        var search = LogSearch("strasse", in: text)
        #expect(search.count == 2)
        #expect(search.current == (text as NSString).range(of: "Straße"))
        search.move(backwards: true)
        #expect(search.current == (text as NSString).range(of: "STRASSE"))
        search.move()
        #expect(search.current == NSRange(location: 63, length: 6))
        var accent = LogSearch("é", in: text)
        #expect(accent.count == 2)
        #expect(accent.current?.length == 2)
        accent.move()
        #expect(accent.current?.length == 1)
        #expect(LogSearch("s", in: "ß").count == 0)
        #expect(LogSearch("ss", in: "sß").current == NSRange(location: 1, length: 1))
    }

    @Test func repetitiveMegabyteTailWithAnEmojiAndALongNearMatch() {
        let body = String(repeating: String(repeating: "a", count: 5_200) + "\n", count: 198)
        let text = "🔎\n" + body + "error: failed\n"
        let query = String(repeating: "a", count: 500) + "z"
        #expect(LogSearch(query, in: text).count == 0)
        let expected = NSRange(location: text.utf16.count, length: 501)
        #expect(LogSearch(query, in: text + query.uppercased()).current == expected)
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
