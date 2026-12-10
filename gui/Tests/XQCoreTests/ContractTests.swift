import Foundation
import Testing
@testable import XQCore

@Suite struct ContractTests {
    func decode<T: Decodable>(_ type: T.Type, _ name: String) throws -> T {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        return try XQDecoding.decoder().decode(T.self, from: cli.fixture(name))
    }

    @Test func idleFixture() throws {
        let s = try decode(QueueStatus.self, "idle")
        #expect(s.builder.mode == .dedicated && s.builder.health == .healthy)
        #expect(s.activeJobId == nil && s.activeJob == nil)
        #expect(s.jobs[0].outcome == .succeeded && s.jobs[0].exitCode == 0)
        #expect(s.jobs[0].phase == nil && s.jobs[0].isTerminal)
        #expect(s.jobs[0].argv == ["xcodebuild", "test", "-scheme", "Team App"])
    }

    @Test func activeFixture() throws {
        let s = try decode(QueueStatus.self, "active")
        #expect(s.activeJob?.id == "job-01" && s.activeJob?.phase == .running)
        #expect(s.jobs[0].runSeconds == 15.5 && s.jobs[0].lastOutputAt != nil)
        #expect(s.jobs[1].phase == .queued && s.jobs[1].branch == "" && s.jobs[1].runSeconds == nil)
        #expect(s.jobs[1].queueSeconds == 10.5)
    }

    @Test func pausedStoppingAndBlockedFixtures() throws {
        let paused = try decode(QueueStatus.self, "paused")
        #expect(paused.paused && paused.readyToEdit && paused.jobs.count == 1)
        let stopping = try decode(QueueStatus.self, "stopping")
        #expect(stopping.activeJob?.phase == .stopping && stopping.jobs[1].phase == .queued)
        let blocked = try decode(QueueStatus.self, "blocked")
        #expect(blocked.builder.health == .blocked)
        #expect(blocked.builder.blockReason?.code == "unsafe_restore")
        #expect(blocked.jobs[0].outcome == .cancelled)
    }

    @Test func singleJobFixtureWithAssetDiagnostics() throws {
        let s = try decode(SingleJobStatus.self, "job")
        #expect(s.job.outcome == .failed)
        #expect(s.job.diagnostic?.code == "required_assets_missing")
        #expect(s.job.assetDiagnostics?.first?.path == "Vendor/Frameworks/Example.zip")
        #expect(s.job.runSeconds == nil && s.job.startedAt == nil)
    }

    @Test func fixturesMatchTheFoundationContract() throws {
        // gui/Tests/XQCoreTests/ContractTests.swift -> repository root
        let root = URL(fileURLWithPath: #filePath).deletingLastPathComponent()
            .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        let source = root.appendingPathComponent("testdata/contracts")
        try #require(FileManager.default.fileExists(atPath: source.path), "XQ-01 fixtures not present")
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        for name in ["active", "blocked", "idle", "job", "paused", "stopping"] {
            let upstream = try Data(contentsOf: source.appendingPathComponent("\(name).json"))
            #expect(try cli.fixture(name) == upstream, "gui copy of \(name).json drifted from testdata/contracts")
        }
    }

    @Test func unknownEnumValuesAreKeptNotRejected() throws {
        let json = #"{"id":"j","sequence":1,"phase":"warming_up","commit":"c","branch":"","source_path":"/s","argv":["a"],"admitted_at":"2026-01-15T10:00:00.250Z","queue_seconds":0}"#
        let job = try XQDecoding.decoder().decode(Job.self, from: Data(json.utf8))
        #expect(job.phase == .unknown("warming_up"))
        #expect(job.admittedAt.timeIntervalSince1970.truncatingRemainder(dividingBy: 1) > 0.2)
    }

    @Test func jobWithoutPhaseOrOutcomeIsRejected() {
        let json = #"{"id":"j","sequence":1,"commit":"c","branch":"","source_path":"/s","argv":["a"],"admitted_at":"2026-01-15T10:00:00Z","queue_seconds":0}"#
        #expect(throws: (any Error).self) { try XQDecoding.decoder().decode(Job.self, from: Data(json.utf8)) }
    }
}
