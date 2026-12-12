import Foundation
import Testing
@testable import XQCore

private let full = ["status", "--json"]
private let recent = full + ["--history-limit", "100"]
private let liveOnly = full + ["--history-limit", "0"]

private func reply(_ data: Data = Data(), exit: Int32 = 0, error: String = "",
                   cut: Bool = false, timeout: Bool = false) -> CommandResult {
    CommandResult(exitCode: exit, stdout: data, stderr: Data(error.utf8), truncated: cut, timedOut: timeout)
}

private func report(_ cli: FakeCLI, _ name: String, omitted: Int? = nil,
                    edit: (inout [String: Any]) -> Void = { _ in }) throws -> CommandResult {
    var status = try JSONSerialization.jsonObject(with: cli.fixture(name)) as! [String: Any]
    status["omitted_history"] = omitted
    edit(&status)
    return reply(try JSONSerialization.data(withJSONObject: status))
}

/// Each status attempt gets its own snapshot, just as a real queue can change
/// between retries. Unexpected requests must not accidentally pass a test.
private actor StatusScript: CommandRunning {
    private var reports: ArraySlice<CommandResult>
    private let holdCall: Int?
    private var held: CheckedContinuation<Void, Never>?
    private var waiting: CheckedContinuation<Void, Never>?
    private(set) var calls: [[String]] = []
    var statusCalls: [[String]] { calls.filter { $0.first == "status" } }

    init(_ reports: [CommandResult], holdCall: Int? = nil) {
        self.reports = reports[...]
        self.holdCall = holdCall
    }

    func waitUntilHeld() async {
        if held == nil { await withCheckedContinuation { waiting = $0 } }
    }

    func release() {
        held?.resume()
        held = nil
    }

    func run(executable: URL, arguments: [String], workingDirectory: URL,
             timeout: TimeInterval) async throws -> CommandResult {
        calls.append(arguments)
        if arguments.first == "logs" { return reply(Data(arguments[1].utf8)) }
        guard arguments.first == "status", let report = reports.popFirst() else {
            Issue.record("Unexpected command \(arguments)")
            throw CancellationError()
        }
        if calls.count == holdCall {
            await withCheckedContinuation {
                held = $0
                waiting?.resume()
                waiting = nil
            }
        }
        return report
    }
}

@MainActor
@Suite struct LargeHistoryTests {
    // Even a parseable prefix must never be treated as a status response.
    private let cut = reply(Data(#"{"schema_version":99}"#.utf8), cut: true)

    @Test func recentHistoryKeepsBothPoolJobsAndTheQueueAndReusesOnlyTheLimit() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        let limited = try report(cli, "active", omitted: 9_900) { status in
            let rows = status["jobs"] as! [[String: Any]]
            var first = rows[0], second = rows[0], queued = rows[1]
            first["id"] = "opaque-active"
            second["id"] = "job-2"; second["sequence"] = 2
            queued["id"] = "job-3"; queued["sequence"] = 3
            let history = (9_904...10_003).map { sequence in
                var row = rows[1]
                row["id"] = "job-\(sequence)"; row["sequence"] = sequence
                row["phase"] = nil; row["outcome"] = "succeeded"
                return row
            }
            status["jobs"] = [first, second, queued] + history
            status["schema_version"] = 2
            status["active_job_id"] = nil
            status["active_job_ids"] = ["job-2", "opaque-active"]
            status["builder"] = ["mode": "dedicated_pool", "path": "/builder-1", "health": "healthy"]
            status["builders"] = ["job-2", "opaque-active"].enumerated().map { index, id in
                ["id": "slot-\(index + 1)", "path": "/builder-\(index + 1)", "health": "healthy",
                 "checkout_verified": false, "active_job_id": id] as [String: Any]
            }
        }
        let complete = try report(cli, "paused")
        let runner = StatusScript([cut, limited, limited, complete, complete])
        let model = QueueViewModel(settings: cli.settings, runner: { runner })
        await model.poll()
        #expect(model.runningJobs.map(\.reference) == ["opaque-active", "job-2"])
        #expect(model.queuedJobs.map(\.reference) == ["job-3"])
        #expect(model.editSafety == .poolBusy(count: 2))
        #expect(model.logText == "opaque-active")
        #expect(model.historyJobs.count == 100 && model.historyJobs.first?.id == "job-10003")
        #expect(model.status?.omittedHistory == 9_900)
        #expect(model.status?.historyNotice?.contains(9_900.formatted()) == true)
        #expect(model.status?.historyNotice?.contains("xq status") == true)
        await model.poll()
        #expect(await runner.statusCalls == [full, recent, recent])
        await model.refresh()
        #expect(model.editSafety == .safeToEdit && model.status?.historyNotice == nil)
        await model.poll()
        #expect(await runner.statusCalls == [full, recent, recent, full, full])
    }

    @Test func zeroLimitCanOmitEveryRowAndAutomaticallyReturnsToFullWhenNothingIsOmitted() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        let active = try report(cli, "active", omitted: 10_000)
        let empty = try report(cli, "paused", omitted: 1) { $0["jobs"] = [] }
        let complete = try report(cli, "paused")
        let runner = StatusScript([cut, cut, active, empty, complete, complete])
        let model = QueueViewModel(settings: cli.settings, runner: { runner })
        await model.poll()
        #expect(model.editSafety == .busy(jobID: "job-1", phase: .running))
        #expect(model.queuedJobs.map(\.id) == ["job-2"])
        #expect(model.historyJobs.isEmpty && model.status?.omittedHistory == 10_000)
        await model.poll()
        #expect(model.status?.jobs.isEmpty == true && model.selectedJobID == nil && model.logText == nil)
        #expect(model.status?.historyNotice?.hasPrefix("1 completed job omitted.") == true)
        #expect(model.editSafety == .safeToEdit)
        await model.poll()
        #expect(model.status?.historyNotice == nil)
        await model.poll()
        #expect(await runner.statusCalls == [full, recent, liveOnly, liveOnly, liveOnly, full])
    }

    @Test func changingRepositoriesOrExecutablesResetsTheWindow() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        let other = try FakeCLI(); defer { other.cleanUp() }
        let limited = try report(cli, "idle", omitted: 1)
        let runner = StatusScript([cut, limited, cut, limited, try report(cli, "idle")])
        let model = QueueViewModel(settings: cli.settings, runner: { runner })
        await model.poll()
        var settings = cli.settings
        settings.repositoryPath = other.repository.path
        model.updateSettings(settings)
        await model.poll()
        model.updateSettings(other.settings)
        await model.poll()
        #expect(await runner.statusCalls == [full, recent, full, recent, full])
        #expect(model.status?.omittedHistory == nil)
    }

    @Test(arguments: [false, true])
    func refreshOrSwitchDuringLimitedPollStartsFresh(switchRepository: Bool) async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        let other = try FakeCLI(); defer { other.cleanUp() }
        let limited = try report(cli, "idle", omitted: 300)
        let complete = try report(cli, "paused")
        let runner = StatusScript([cut, limited, switchRepository ? cut : limited, complete, complete], holdCall: 3)
        let model = QueueViewModel(settings: cli.settings, runner: { runner })
        await model.poll()
        let poll = Task { await model.poll() }
        await runner.waitUntilHeld()
        if switchRepository {
            model.updateSettings(other.settings)
            await model.poll()
            // A cancelled poll that returns a cut report must not retry or
            // change the new repository's next request to live-only.
            await runner.release()
        } else {
            Task { await runner.release() }
            await model.refresh()
        }
        await poll.value
        #expect(model.status?.omittedHistory == nil && model.editSafety == .safeToEdit)
        await model.poll()
        #expect(await runner.calls == [full, recent, recent, full, full])
    }

    @Test func confirmationRechecksTheActiveJobAndKeepsTheWindowAfterAnAction() async throws {
        let cli = try FakeCLI.controlQueue(); defer { cli.cleanUp() }
        let active = try report(cli, "active", omitted: 300)
        let changed = try report(cli, "paused", omitted: 301)
        let runner = StatusScript([cut, active, changed, changed])
        let model = QueueViewModel(settings: cli.settings, runner: { runner })
        await model.poll()
        await model.cancelAction(for: try #require(model.activeJob))()
        await model.confirm(try #require(model.pendingConfirmation))
        #expect(model.pendingConfirmation == nil && model.actionError == nil)
        #expect(model.editSafety == .safeToEdit && model.status?.omittedHistory == 301)
        #expect(await runner.calls == [full, recent, ["logs", "job-1", "--tail", "200"], recent, recent])
    }

    @Test func onlySuccessfulTruncatedQueueStatusRetries() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        let valid = try cli.fixture("paused")
        for failure in [
            reply(valid, exit: 1, error: "access refused", cut: true),
            reply(valid, cut: true, timeout: true),
            reply(Data(valid.dropLast(3))),
            reply(Data(#"{"schema_version":3}"#.utf8))
        ] {
            let runner = StatusScript([failure])
            let client = try cli.settings.makeClient(runner: runner)
            await #expect(throws: XQError.self) { try await client.queueStatus() }
            #expect(await runner.calls == [full])
        }
        let runner = StatusScript([cut])
        let client = try cli.settings.makeClient(runner: runner)
        await #expect(throws: XQError.malformedOutput(command: "status", detail: "output exceeded the size limit")) {
            try await client.jobStatus("opaque-id")
        }
        #expect(await runner.calls == [["status", "opaque-id", "--json"]])
    }

    @Test func failedFallbackKeepsLastSnapshotWithoutEditClearanceOrFurtherRetries() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        let complete = try report(cli, "paused")
        let legacy = "xq status: flag provided but not defined: -history-limit"
        let failures = [
            reply(exit: 2, error: legacy),
            reply(complete.stdout, exit: 1, error: "store unavailable", cut: true),
            reply(complete.stdout, cut: true, timeout: true),
            reply(Data(complete.stdout.dropLast())),
            try report(cli, "paused", omitted: -1),
            try report(cli, "paused") { $0["schema_version"] = 3 },
            try report(cli, "paused") { $0["schema_version"] = 2 },
            try report(cli, "paused") { $0["active_job_id"] = "missing" },
            try report(cli, "paused") { status in
                status["active_job_id"] = "job-777"
                status["active_job_ids"] = [String]()
            }
        ]
        for failure in failures {
            let runner = StatusScript([complete, cut, failure, complete])
            let model = QueueViewModel(settings: cli.settings, runner: { runner })
            await model.poll()
            let snapshot = try #require(model.snapshot)
            #expect(model.editSafety == .safeToEdit)
            await model.poll()
            let diagnostic = QueueDiagnostic(error: try #require(model.diagnosticError))
            #expect(model.snapshot == snapshot && model.editSafety == nil)
            #expect(!model.canCancel(snapshot.status.jobs[0]))
            #expect(await runner.calls == [full, full, recent])
            if failure.exitCode != 0 { #expect(diagnostic.details.contains(failure.stderrString)) }
            if failure.exitCode == 2 {
                #expect(diagnostic.explanation?.contains("--history-limit") == true)
                #expect(diagnostic.repair == .settings)
            }
            await model.poll()
            #expect(await runner.calls == [full, full, recent, recent])
            #expect(model.editSafety == .safeToEdit && model.connectionError == nil)
        }
    }

    @Test func noPartialSnapshotEvenWhenLiveJobsAloneExceedTheBound() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        let runner = StatusScript([cut, cut, reply(try cli.fixture("paused"), cut: true), cut, try report(cli, "paused")])
        let model = QueueViewModel(settings: cli.settings, runner: { runner })
        await model.poll()
        #expect(await runner.calls == [full, recent, liveOnly])
        #expect(model.snapshot == nil && model.editSafety == nil && model.canRetryFullHistory)
        let diagnostic = QueueDiagnostic(error: try #require(model.diagnosticError))
        #expect(diagnostic.details.contains("size limit"))
        #expect(diagnostic.explanation?.contains("--history-limit 0") == true)
        await model.poll()
        #expect(await runner.calls == [full, recent, liveOnly, liveOnly])
        await model.refresh()
        #expect(await runner.calls == [full, recent, liveOnly, liveOnly, full])
        #expect(model.editSafety == .safeToEdit && !model.canRetryFullHistory)
    }
}
