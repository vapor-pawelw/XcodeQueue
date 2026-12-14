import Foundation
import Testing
@testable import XQCore

/// Suspend one read, ignoring task cancellation like an already-launched CLI.
/// New reads can finish before the suspended one returns success or failure.
private actor DelayedReadRunner: CommandRunning {
    let delayed: String
    let fail: Bool
    private var active: Data
    let stale: Data
    private var didDelay = false
    private var blocked: CheckedContinuation<Void, Never>?
    private var waiting: CheckedContinuation<Void, Never>?
    private(set) var logIDs: [String] = []

    init(_ command: String, fail: Bool = false, cli: FakeCLI) throws {
        delayed = command
        self.fail = fail
        active = try cli.fixture("active")
        stale = try cli.fixture("blocked")
    }

    func waitForRead() async {
        if didDelay { return }
        await withCheckedContinuation { waiting = $0 }
    }

    func release() {
        blocked?.resume()
        blocked = nil
    }

    func setStatus(_ data: Data) { active = data }

    func run(executable: URL, arguments: [String], workingDirectory: URL,
             timeout: TimeInterval) async throws -> CommandResult {
        let logs = arguments.first == "logs"
        if logs { logIDs.append(arguments[1]) }
        let old = !didDelay && arguments.first == delayed
        if old {
            didDelay = true
            await withCheckedContinuation { continuation in
                blocked = continuation
                waiting?.resume()
                waiting = nil
            }
        }
        let output = logs ? Data((old ? "obsolete" : "current \(arguments[1])").utf8) : (old ? stale : active)
        return CommandResult(exitCode: old && fail ? 1 : 0, stdout: output, stderr: Data("old failure".utf8),
                             truncated: false, timedOut: false)
    }
}

@MainActor
@Suite struct QueueRefreshTests {
    @Test func openingAJobLoadsItsTailWithoutAnotherStatusPoll() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        try cli.setStatus("active")
        try cli.write("first", as: "logs.txt")
        let model = cli.viewModel()
        await model.poll()
        #expect(model.selectedJobID == "job-1")

        model.selectedJobID = "job-2"
        try cli.write("new selection", as: "logs.txt")
        let before = cli.calls().count
        await model.loadOutputIfNeeded(for: "job-1")
        await model.loadOutputIfNeeded(for: "job-2")
        await model.loadOutputIfNeeded(for: "job-2")
        #expect(model.logText == "new selection")
        #expect(Array(cli.calls().dropFirst(before)) == [["logs", "job-2", "--tail", "200"]])
    }

    @Test func pollingReadsThroughCompletionAndOnlyCachesSuccessfulFinalOutput() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        func logCalls() -> Int { cli.calls().filter { $0.first == "logs" }.count }
        let model = cli.viewModel()
        try cli.setStatus("active")
        try cli.write("first", as: "logs.txt")
        await model.poll()
        try cli.write("running", as: "logs.txt")
        await model.poll()
        #expect(model.logText == "running")
        #expect(logCalls() == 2)

        try cli.setStatus("idle")
        try cli.write("temporary failure", as: "fail-logs")
        await model.poll()
        #expect(model.logText == "running" && model.logError != nil)
        try FileManager.default.removeItem(at: cli.directory.appendingPathComponent("fail-logs"))
        try cli.write("final", as: "logs.txt")
        await model.poll()
        #expect(model.logText == "final" && model.logError == nil)
        for _ in 0..<3 { await model.poll() }
        #expect(logCalls() == 4)
        #expect(cli.calls().filter { $0.first == "status" }.count == 7)

        try cli.write("manual retry", as: "logs.txt")
        await model.refresh()
        #expect(model.logText == "manual retry" && logCalls() == 5)
        model.logTail = 25
        await model.poll()
        #expect(cli.calls().last == ["logs", "job-1", "--tail", "25"])
        model.selectedJobID = nil
        model.selectedJobID = "job-1"
        try cli.write("", as: "logs.txt")
        await model.poll()
        await model.poll()
        #expect(model.selectedJobOutput == .empty)
        #expect(logCalls() == 7, "an empty final read is also complete")
    }

    @Test func automaticPollKeepsCheckingStatusWithoutRereadingHistory() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        try cli.setStatus("idle")
        try cli.write("final", as: "logs.txt")
        let model = cli.viewModel()
        model.selectedJobID = "job-1"
        model.pollInterval = .milliseconds(25)
        model.startPolling()
        defer { model.stopPolling() }
        // The helper records its argv before returning stdout. Polling is
        // independent of log completion, especially on a busy test machine.
        let deadline = ContinuousClock.now + .seconds(15)
        while ContinuousClock.now < deadline {
            if model.logText == "final", cli.calls().filter({ $0.first == "status" }).count >= 3 { break }
            try await Task.sleep(for: .milliseconds(25))
        }
        #expect(cli.calls().filter { $0.first == "status" }.count >= 3)
        #expect(cli.calls().filter { $0.first == "logs" }.count == 1)
        #expect(model.logText == "final")
    }

    @Test(arguments: ["active", "idle"])
    func reusedIDNeverShowsPreviousOutputWhenTheNewReadFails(fixture: String) async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        try cli.setStatus(fixture)
        try cli.write("old output", as: "logs.txt")
        let model = cli.viewModel()
        model.selectedJobID = "job-1"
        await model.poll()
        #expect(model.logText == "old output")
        try cli.setStatus(fixture) { queue in
            var jobs = queue["jobs"] as! [[String: Any]]
            jobs[0]["admitted_at"] = "2026-01-15T10:00:01Z"
            queue["jobs"] = jobs
        }
        try cli.write("unavailable", as: "fail-logs")
        await model.poll()
        #expect(model.selectedJobID == "job-1" && model.logText == nil)
        guard case .unavailable = model.selectedJobOutput else {
            Issue.record("Output from a previous admission must be removed")
            return
        }
        try FileManager.default.removeItem(at: cli.directory.appendingPathComponent("fail-logs"))
        try cli.write("replacement", as: "logs.txt")
        await model.poll()
        #expect(model.selectedJobOutput == .captured("replacement", refreshIssue: nil))
    }

    @Test(arguments: ["status", "logs"], [true, false])
    func settingsGenerationRejectsLateSuccessAndFailureIncludingABA(command: String, fail: Bool) async throws {
        let original = try FakeCLI(); defer { original.cleanUp() }
        let other = try FakeCLI(); defer { other.cleanUp() }
        for backToOriginal in [false, true] {
            let runner = try DelayedReadRunner(command, fail: fail, cli: original)
            let model = QueueViewModel(settings: original.settings, runner: { runner })
            let read = Task { await model.poll() }
            await runner.waitForRead()
            model.updateSettings(other.settings)
            if backToOriginal { model.updateSettings(original.settings) }
            #expect(model.snapshot == nil && model.lastSuccessfulRefresh == nil)
            #expect(model.selectedJobID == nil && model.logText == nil && model.logError == nil)
            await model.poll()
            let expected = backToOriginal ? original : other
            #expect(model.snapshot?.worktreePath == expected.repository.path)
            #expect(model.selectedJobID == "job-1" && model.logText == "current job-1")
            let current = model.snapshot

            await runner.release()
            await read.value
            #expect(model.snapshot == current)
            #expect(model.connectionError == nil && model.logError == nil)
            #expect(model.logText == "current job-1")
            #expect(!model.isRefreshing)
        }
    }

    @Test(arguments: ["status", "logs"])
    func switchingSettingsStopsTheSupersededRead(command: String) async throws {
        let old = try FakeCLI(); defer { old.cleanUp() }
        let new = try FakeCLI(); defer { new.cleanUp() }
        try old.setStatus("active")
        try new.setStatus("active")
        try new.write("new repository", as: "logs.txt")
        let script = """
            #!/bin/sh
            if [ "$1" != "\(command)" ]; then exec /bin/cat ../status.json; fi
            trap '' TERM
            echo waiting > ready
            exec /bin/sleep 5
            """
        try script.write(to: old.executable, atomically: false, encoding: .utf8)
        let model = old.viewModel()
        let oldRead = Task { await model.poll() }
        let ready = old.repository.appendingPathComponent("ready").path
        for _ in 0..<200 where !FileManager.default.fileExists(atPath: ready) {
            try await Task.sleep(for: .milliseconds(10))
        }
        #expect(FileManager.default.fileExists(atPath: ready))
        let start = ContinuousClock.now
        model.updateSettings(new.settings)
        await model.poll()
        await oldRead.value
        #expect(start.duration(to: .now) < .seconds(3))
        #expect(model.snapshot?.worktreePath == new.repository.path)
        #expect(model.logText == "new repository" && model.logError == nil)
        #expect(model.connectionError == nil)
    }

    @Test(arguments: ["job-1", "job-2"])
    func selectionDuringLogReadRefetchesEvenWhenItReturnsToTheSameID(selected: String) async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        let runner = try DelayedReadRunner("logs", cli: cli)
        let model = QueueViewModel(settings: cli.settings, runner: { runner })
        let read = Task { await model.poll() }
        await runner.waitForRead()
        model.selectedJobID = "job-2"
        model.selectedJobID = selected
        await runner.release()
        await read.value
        #expect(model.selectedJobID == selected)
        #expect(model.logText == "current \(selected)")
        #expect(await runner.logIDs == ["job-1", selected])
    }

    @Test func completionSupersedesAnInFlightRunningLogAndFetchesFinalOutputOnce() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        let runner = try DelayedReadRunner("logs", cli: cli)
        let model = QueueViewModel(settings: cli.settings, runner: { runner })
        let running = Task { await model.poll() }
        await runner.waitForRead()
        await runner.setStatus(try cli.fixture("idle"))
        let completed = Task { await model.poll() }
        for _ in 0..<500 where model.selectedJob?.isTerminal != true {
            try await Task.sleep(for: .milliseconds(5))
        }
        #expect(model.selectedJob?.isTerminal == true, "status must progress while logs are pending")
        await runner.release()
        await running.value
        await completed.value
        #expect(model.logText == "current job-1")
        await model.poll()
        #expect(await runner.logIDs == ["job-1", "job-1"])
    }
}
