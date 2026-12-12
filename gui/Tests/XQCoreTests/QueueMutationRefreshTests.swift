import Foundation
import Observation
import Testing
@testable import XQCore

/// The pre-command poll deliberately ignores cancellation. Each stop can be
/// released independently, including after a later request has completed.
private actor MutationRunner: CommandRunning {
    enum Stop: Hashable { case oldRead, command, freshRead, log(Int) }

    private let repository: URL
    private let before: Data
    private let after: Data
    private let refuse: Bool
    private let disconnect: Bool
    private let heldLogs: Int
    private var stopped: [Stop: CheckedContinuation<Void, Never>] = [:]
    private var released: Set<Stop> = []
    private var completedCommand = false
    private(set) var oldReads = 0
    private(set) var freshReads = 0
    private(set) var otherReads = 0
    private(set) var commands: [[String]] = []
    private(set) var logIDs: [String] = []
    private(set) var cancelledLogs = 0

    init(_ cli: FakeCLI, paused: Bool = true, refuse: Bool = false, disconnect: Bool = false,
         heldLogs: Int = 0) throws {
        repository = cli.repository
        self.refuse = refuse
        self.disconnect = disconnect
        self.heldLogs = heldLogs
        before = try Self.pool(cli, running: !paused)
        after = try Self.pool(cli, running: paused)
    }

    private static func pool(_ cli: FakeCLI, running: Bool) throws -> Data {
        var queue = try JSONSerialization.jsonObject(with: cli.fixture("active")) as! [String: Any]
        var jobs = queue["jobs"] as! [[String: Any]]
        for index in jobs.indices { jobs[index]["phase"] = running ? "running" : "queued" }
        queue["jobs"] = jobs
        queue["schema_version"] = 2
        queue["guarded_abort"] = true
        queue["guarded_cancel"] = true
        queue["paused"] = !running
        queue["ready_to_edit"] = !running
        queue["active_job_id"] = nil
        queue["active_job_ids"] = running ? ["job-1", "job-2"] : []
        queue["builder"] = ["mode": "dedicated_pool", "path": "/builder-1", "health": "healthy"]
        queue["builders"] = (1...2).map { number in
            var slot: [String: Any] = ["id": "slot-\(number)", "path": "/builder-\(number)",
                                       "health": "healthy", "checkout_verified": !running]
            if running { slot["active_job_id"] = "job-\(number)" }
            return slot
        }
        return try JSONSerialization.data(withJSONObject: queue)
    }

    private func hold(_ stop: Stop) async {
        guard !released.contains(stop) else { return }
        let watchdog = Task {
            do { try await Task.sleep(for: .seconds(30)) } catch { return }
            guard stopped[stop] != nil else { return }
            Issue.record("Timed out waiting to release \(stop)")
            release(stop)
        }
        defer { watchdog.cancel() }
        await withCheckedContinuation { stopped[stop] = $0 }
    }

    func waitFor(_ stop: Stop) async throws {
        // A missing request should fail the test instead of hanging the suite.
        let deadline = ContinuousClock.now + .seconds(20)
        while stopped[stop] == nil, ContinuousClock.now < deadline {
            try await Task.sleep(for: .milliseconds(5))
        }
        #expect(stopped[stop] != nil, "missing \(stop)")
    }

    func release(_ stop: Stop) {
        released.insert(stop)
        stopped.removeValue(forKey: stop)?.resume()
    }

    func waitForNextStatus() async throws {
        let previous = freshReads
        let deadline = ContinuousClock.now + .seconds(5)
        while freshReads == previous, ContinuousClock.now < deadline {
            try await Task.sleep(for: .milliseconds(5))
        }
        #expect(freshReads > previous, "a log read blocked the next status")
    }

    func run(executable: URL, arguments: [String], workingDirectory: URL,
             timeout: TimeInterval) async throws -> CommandResult {
        func result(_ data: Data = Data(), failure: String? = nil) -> CommandResult {
            CommandResult(exitCode: failure == nil ? 0 : 1, stdout: data, stderr: Data((failure ?? "").utf8),
                          truncated: false, timedOut: false)
        }
        switch arguments.first {
        case "status":
            if workingDirectory.path != repository.path {
                otherReads += 1
                return result(before)
            }
            if !completedCommand {
                oldReads += 1
                if oldReads == 2 && heldLogs == 0 { await hold(.oldRead) }
                return result(before)
            }
            freshReads += 1
            if freshReads == 1 {
                await hold(.freshRead)
                if disconnect { return result(failure: "status unavailable") }
            }
            return result(after)
        case "logs":
            logIDs.append(arguments[1])
            if logIDs.count <= heldLogs {
                await hold(.log(logIDs.count))
                if Task.isCancelled { cancelledLogs += 1 }
                return result(Data("obsolete".utf8))
            }
            return result(Data("live".utf8))
        default:
            commands.append(arguments)
            await hold(.command)
            completedCommand = true
            return result(failure: refuse ? "request refused" : nil)
        }
    }
}

@MainActor
@Suite struct QueueMutationRefreshTests {
    @Test(arguments: [true, false])
    func resumeAndRefusedCancelRequireEvidenceAfterTheCommand(cancel: Bool) async throws {
        let cli = try FakeCLI.controlQueue(); defer { cli.cleanUp() }
        let runner = try MutationRunner(cli, refuse: cancel)
        let model = QueueViewModel(settings: cli.settings, runner: { runner })
        await model.poll()
        #expect(model.editSafety == .safeToEdit)
        let queued = try #require(model.queuedJobs.first)
        let old = Task { await model.poll() }
        try await runner.waitFor(.oldRead)

        let action = Task {
            if cancel { await model.cancelAction(for: queued)() } else { await model.resume() }
        }
        try await runner.waitFor(.command)
        #expect(model.actionInFlight)
        #expect(model.editSafety == nil)
        await runner.release(.command)
        try await runner.waitFor(.freshRead)
        #expect(model.editSafety == nil)

        await runner.release(.oldRead)
        await old.value
        #expect(model.isRefreshing)
        #expect(model.editSafety == nil && model.connectionError == nil)
        await runner.release(.freshRead)
        await action.value
        #expect(!model.actionInFlight && !model.isRefreshing)
        #expect(model.editSafety == .poolBusy(count: 2))
        #expect(model.runningJobs.count == 2 && model.queuedJobs.isEmpty)
        if cancel { #expect(model.actionError?.contains("request refused") == true) }
        else { #expect(model.actionError == nil) }
        #expect(await runner.commands == (cancel ? [["cancel", "job-1", "--if-queued"]] : [["resume"]]))
        #expect(await runner.freshReads == 1)
    }

    @Test func concurrentRefreshesWaitForOnePostPauseStatusWithoutChangingSettings() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        let runner = try MutationRunner(cli, paused: false)
        let model = QueueViewModel(settings: cli.settings, runner: { runner })
        await model.poll()
        #expect(model.editSafety == .poolBusy(count: 2))
        withObservationTracking {
            _ = model.settings
        } onChange: {
            Issue.record("A queue command must not trigger settings observers")
        }
        let action = Task { await model.pause() }
        try await runner.waitFor(.command)
        await runner.release(.oldRead)
        // Each waiter signals on the main actor just before entering refresh.
        let arrived = AsyncStream<Void>.makeStream()
        let waiters = (0..<4).map { index in
            Task {
                arrived.continuation.yield(())
                if index.isMultiple(of: 2) { await model.poll() } else { await model.refresh() }
                return model.editSafety
            }
        }
        var arrivals = arrived.stream.makeAsyncIterator()
        for _ in waiters { await arrivals.next() }
        arrived.continuation.finish()
        #expect(await runner.oldReads == 1)
        await runner.release(.command)
        try await runner.waitFor(.freshRead)
        #expect(model.editSafety == nil)
        await runner.release(.freshRead)
        await action.value
        for waiter in waiters { #expect(await waiter.value == .safeToEdit) }
        #expect(await runner.commands == [["pause"]])
        #expect(await runner.freshReads == 1)
    }

    @Test(arguments: [true, false])
    func confirmedCommandsReadAgainAfterTheirPreflight(cancel: Bool) async throws {
        let cli = try FakeCLI.controlQueue(); defer { cli.cleanUp() }
        let runner = try MutationRunner(cli, paused: false)
        let model = QueueViewModel(settings: cli.settings, runner: { runner })
        await model.poll()
        let old = Task { await model.poll() }
        try await runner.waitFor(.oldRead)
        if cancel { await model.cancelAction(for: try #require(model.selectedJob))() }
        else { model.requestAbortAndPause() }
        let confirmation = try #require(model.pendingConfirmation)
        let action = Task { await model.confirm(confirmation) }
        try await runner.waitFor(.command)
        #expect(await runner.oldReads == 3, "initial status, held poll and confirmation check")
        await runner.release(.command)
        try await runner.waitFor(.freshRead)
        #expect(model.editSafety == nil)
        await runner.release(.freshRead)
        await action.value
        #expect(model.editSafety == .safeToEdit)
        await runner.release(.oldRead)
        await old.value
        #expect(model.editSafety == .safeToEdit && model.connectionError == nil)
        #expect(await runner.freshReads == 1)
        let expected = cancel ? ["cancel", "job-1"] : ["pause", "--abort", "--if-active", "job-1"]
        #expect(await runner.commands == [expected])
    }

    @Test(arguments: [true, false])
    func lateSuccessCannotUndoAFailedPostCommandStatus(refuse: Bool) async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        let runner = try MutationRunner(cli, refuse: refuse, disconnect: true)
        let model = QueueViewModel(settings: cli.settings, runner: { runner })
        await model.poll()
        let previous = try #require(model.snapshot)
        let old = Task { await model.poll() }
        try await runner.waitFor(.oldRead)
        await runner.release(.command)
        await runner.release(.freshRead)
        await model.resume()
        #expect(model.connectionError != nil && model.editSafety == nil)
        await runner.release(.oldRead)
        await old.value
        #expect(model.snapshot == previous && model.lastSuccessfulRefresh == previous.fetchedAt)
        #expect(model.editSafety == nil)
        if refuse { #expect(model.actionError?.contains("request refused") == true) }
        else { #expect(model.actionError == nil) }
        #expect(model.connectionError == .commandFailed(command: "status", exitCode: 1, stderr: "status unavailable"))
        await model.poll()
        #expect(model.connectionError == nil && model.editSafety == .poolBusy(count: 2))
        #expect(await runner.freshReads == 2)
    }

    @Test func delayedLogCannotReplaceNewOutputForTheSameJobAfterResume() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        let runner = try MutationRunner(cli, heldLogs: 1)
        let model = QueueViewModel(settings: cli.settings, runner: { runner })
        model.selectedJobID = "job-1"
        let old = Task { await model.poll() }
        try await runner.waitFor(.log(1))
        await runner.release(.command)
        await runner.release(.freshRead)
        await model.resume()
        #expect(model.editSafety == .poolBusy(count: 2) && !model.actionInFlight)
        await runner.release(.log(1))
        await old.value
        #expect(model.logText == "live" && model.logError == nil)
        #expect(await runner.cancelledLogs == 1)
        #expect(await runner.logIDs == ["job-1", "job-1"])
    }

    @Test func repeatedSelectionChangesCannotStarveStatusOrResume() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        let runner = try MutationRunner(cli, heldLogs: 5)
        let model = QueueViewModel(settings: cli.settings, runner: { runner })
        model.selectedJobID = "job-1"
        model.pollInterval = .milliseconds(20)
        model.startPolling()
        defer { model.stopPolling() }
        try await runner.waitFor(.log(1))
        #expect(model.editSafety == .safeToEdit)
        await runner.release(.command)
        await runner.release(.freshRead)
        await model.resume()
        #expect(model.editSafety == .poolBusy(count: 2) && !model.actionInFlight)

        for index in 1...5 {
            try await runner.waitFor(.log(index))
            // Progress is required while this particular log is still held.
            try await runner.waitForNextStatus()
            #expect(model.editSafety == .poolBusy(count: 2))
            model.selectedJobID = index.isMultiple(of: 2) ? "job-1" : "job-2"
            await runner.release(.log(index))
        }
        await model.poll()
        #expect(await runner.cancelledLogs == 5)
        #expect(await runner.logIDs.prefix(6) == ["job-1", "job-2", "job-1", "job-2", "job-1", "job-2"])
        #expect(model.logText == "live" && model.logError == nil)
    }

    @Test(arguments: [false, true])
    func switchingRepositoriesDuringACommandDoesNotRetargetItsRefresh(returnToOriginal: Bool) async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        let other = try FakeCLI(); defer { other.cleanUp() }
        let runner = try MutationRunner(cli, refuse: true)
        let model = QueueViewModel(settings: cli.settings, runner: { runner })
        await model.poll()
        let action = Task { await model.resume() }
        try await runner.waitFor(.command)
        model.updateSettings(other.settings)
        await model.poll()
        #expect(model.snapshot?.worktreePath == other.repository.path)
        #expect(model.editSafety == .safeToEdit)
        let otherSnapshot = model.snapshot
        if returnToOriginal {
            model.updateSettings(cli.settings)
            #expect(model.editSafety == nil)
        }
        await runner.release(.command)
        await action.value
        if returnToOriginal {
            try await runner.waitFor(.freshRead)
            #expect(model.editSafety == nil)
            let release = Task { await runner.release(.freshRead) }
            await model.poll()
            await release.value
            #expect(model.editSafety == .poolBusy(count: 2))
            #expect(await runner.freshReads == 1)
        } else {
            #expect(model.snapshot == otherSnapshot)
            #expect(await runner.freshReads == 0)
        }
        #expect(await runner.otherReads == 1)
        #expect(model.actionError == nil && model.connectionError == nil)
    }
}
