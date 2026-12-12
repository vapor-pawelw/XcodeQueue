import Foundation
import Testing
@testable import XQCore

@MainActor
@Suite struct LogDepthTests {
    @Test func onlyAnExplicitChoiceExpandsTheSelectedJob() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        try cli.setStatus("active")
        try cli.write("output\n", as: "logs.txt")
        let model = cli.viewModel()
        await model.refresh()
        #expect(LogDepth.allCases.map(\.rawValue) == [200, 2_000, 10_000])
        #expect(model.logTail == 200)
        let original = cli.calls()
        await model.requestLogDepth(.standard, for: "job-1")
        await model.requestLogDepth(.maximum, for: "job-2")
        #expect(cli.calls() == original)

        await model.requestLogDepth(.maximum, for: "job-1")
        model.selectedJobID = "job-1"
        #expect(model.logTail == 10_000)
        #expect(model.editSafety == .busy(jobID: "job-1", phase: .running))
        model.selectedJobID = "job-2"
        #expect(model.logTail == 200)
        #expect(model.selectedJobOutput == .loading)
        await model.refresh()
        model.selectedJobID = "job-1"
        await model.refresh()
        #expect(cli.calls().filter { $0.first == "logs" } == [
            ["logs", "job-1", "--tail", "200"],
            ["logs", "job-1", "--tail", "10000"],
            ["logs", "job-2", "--tail", "200"],
            ["logs", "job-1", "--tail", "200"],
        ])
        #expect(cli.calls().allSatisfy { $0.first == "logs" || $0 == ["status", "--json"] })
    }

    @Test func fallbackDuringDepthChangeReadsTheReplacementAt200() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        try cli.setStatus("active")
        try cli.write("old job\n", as: "logs.txt")
        let model = cli.viewModel()
        model.selectedJobID = "job-2"
        await model.refresh()
        try cli.setStatus("active") { status in
            status["jobs"] = (status["jobs"] as? [[String: Any]])?.filter { $0["id"] as? String == "job-1" }
        }
        await model.requestLogDepth(.expanded, for: "job-2")
        #expect(model.selectedJobID == "job-1" && model.logTail == 200)
        #expect(cli.calls().last == ["logs", "job-1", "--tail", "200"])
    }

    @Test func disconnectedQueueKeepsLastOutputWithoutRequestingMore() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        try cli.setStatus("active")
        try cli.write("last known\n", as: "logs.txt")
        let model = cli.viewModel()
        await model.refresh()
        try cli.write("disconnected", as: "fail-status")
        await model.refresh()
        let before = cli.calls()
        await model.requestLogDepth(.expanded, for: "job-1")
        #expect(cli.calls() == before)
        #expect(model.editSafety == nil && model.logTail == 200)
        #expect(model.logText == "last known\n")
    }

    @Test func failedExpansionDoesNotRelabelTheOldTail() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        try cli.setStatus("idle")
        try cli.write("recent\n", as: "logs.txt")
        let model = cli.viewModel()
        model.selectedJobID = "job-1"
        await model.refresh()
        try cli.write("log unavailable", as: "fail-logs")
        await model.requestLogDepth(.expanded, for: "job-1")
        #expect(model.logText == nil && model.logError != nil)
        #expect(model.connectionError == nil)
        try FileManager.default.removeItem(at: cli.directory.appendingPathComponent("fail-logs"))
        await model.requestLogDepth(.standard, for: "job-1")
        #expect(model.selectedJobOutput == .captured("recent\n", refreshIssue: nil))
    }

    @Test func changingDepthKeepsTheSameRepeatedDiagnosticInBothDirections() throws {
        let line = "⚠️ error: duplicate\n"
        let recent = line + line
        let expanded = "earlier\n" + line + recent
        var matches = LogSearch("error:", in: recent)
        let initial = try #require(matches.current)
        #expect(LogText.retained(initial, from: recent, in: recent, depthChanged: true) == initial)
        matches.move()
        let second = try #require(matches.current)
        // Normal polling appends new lines, even when they are identical.
        #expect(LogText.retained(second, from: recent, in: recent + line) == second)
        let retained = LogText.retained(second, from: recent, in: expanded, depthChanged: true)
        var deeper = LogSearch("error:", in: expanded, retaining: retained)
        #expect(deeper.position == 3)
        let last = try #require(deeper.current)
        #expect(LogText.retained(last, from: expanded, in: recent, depthChanged: true) == second)
        deeper.move()
        #expect(deeper.position == 1)
        let first = try #require(deeper.current)
        #expect(LogText.retained(first, from: expanded, in: recent, depthChanged: true) == nil)
    }
}
