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
    private var after: Data
    private let refuse: Bool
    private let disconnect: Bool
    private let heldLogs: Int
    private let sharedQueue: Bool
    private var stopped: [Stop: CheckedContinuation<Void, Never>] = [:]
    private var released: Set<Stop> = []
    private var completedCommand = false
    private(set) var oldReads = 0
    private(set) var freshReads = 0
    private(set) var otherReads = 0
    private(set) var commands: [[String]] = []
    private(set) var logIDs: [String] = []
    private(set) var logTails: [String] = []
    private(set) var cancelledLogs = 0

    init(_ cli: FakeCLI, paused: Bool = true, refuse: Bool = false, disconnect: Bool = false,
         heldLogs: Int = 0, sharedQueue: Bool = false) throws {
        repository = cli.repository
        self.refuse = refuse
        self.disconnect = disconnect
        self.heldLogs = heldLogs
        self.sharedQueue = sharedQueue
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

    func setPostCommandStatus(_ status: Data) { after = status }

    func waitForNextStatus() async throws {
        let previous = freshReads
        let deadline = ContinuousClock.now + .seconds(5)
        while freshReads == previous, ContinuousClock.now < deadline {
            try await Task.sleep(for: .milliseconds(5))
        }
        #expect(freshReads > previous, "automatic status polling stalled")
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
                guard sharedQueue else { return result(before) }
                if !completedCommand {
                    if otherReads == 2 { await hold(.oldRead) }
                    return result(before)
                }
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
            logTails.append(arguments[3])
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
        let cli = try FakeCLI.controlQueue(); defer { cli.cleanUp() }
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
        let cli = try FakeCLI.controlQueue(); defer { cli.cleanUp() }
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
        let cli = try FakeCLI.controlQueue(); defer { cli.cleanUp() }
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
        let cli = try FakeCLI.controlQueue(); defer { cli.cleanUp() }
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

    @Test func explicitRefreshFetchesFinalOutputAfterPauseAndCompletionInterruptTwoReads() async throws {
        let cli = try FakeCLI.controlQueue(); defer { cli.cleanUp() }
        let runner = try MutationRunner(cli, paused: false, heldLogs: 3)
        let model = QueueViewModel(settings: cli.settings, runner: { runner })
        await runner.release(.log(1))
        await model.poll()
        try #require(model.logText == "obsolete")
        let poll = Task { await model.poll() }
        try await runner.waitFor(.log(2))
        await runner.release(.command)
        await runner.release(.freshRead)
        await model.pause()
        await runner.release(.log(2))
        try await runner.waitFor(.log(3))
        try await runner.setPostCommandStatus(cli.fixture("idle"))
        let refresh = Task { await model.refresh() }
        let deadline = ContinuousClock.now + .seconds(5)
        while model.selectedJob?.isTerminal != true, ContinuousClock.now < deadline {
            try await Task.sleep(for: .milliseconds(5))
        }
        await runner.release(.log(3))
        await refresh.value
        await poll.value
        #expect(model.selectedJob?.isTerminal == true)
        #expect(await runner.cancelledLogs == 2)
        #expect(model.selectedJobOutput == .captured("live", refreshIssue: nil))
        #expect(await runner.logIDs.count == 4)
    }

    @Test func switchingDuringTheFinalReadReleasesControlsForTheNewQueue() async throws {
        let cli = try FakeCLI.controlQueue(); defer { cli.cleanUp() }
        let other = try FakeCLI.controlQueue(); defer { other.cleanUp() }
        let runner = try MutationRunner(cli)
        let model = QueueViewModel(settings: cli.settings, runner: { runner })
        await model.poll()
        await runner.release(.command)
        let resume = Task { await model.resume() }
        try await runner.waitFor(.freshRead)
        #expect(model.canSwitchRepository && !model.canResume && !model.canPause)
        let suite = "xq-switch-after-command-" + UUID().uuidString
        let defaults = try #require(UserDefaults(suiteName: suite))
        defer { defaults.removePersistentDomain(forName: suite) }
        try model.openRepository(at: other.repository.path, defaults: defaults)
        await model.poll()
        #expect(model.snapshot?.worktreePath == other.repository.path)
        #expect(!model.actionInFlight && model.editSafety == .safeToEdit)
        await runner.release(.freshRead)
        await resume.value
        #expect(model.status?.paused == true && !model.actionInFlight)
    }

    @Test func supersededAutomaticPollCannotHoldTheSchedulerAfterResume() async throws {
        let cli = try FakeCLI.controlQueue(); defer { cli.cleanUp() }
        let runner = try MutationRunner(cli)
        let model = QueueViewModel(settings: cli.settings, runner: { runner })
        model.pollInterval = .milliseconds(20)
        model.startPolling()
        defer { model.stopPolling() }
        try await runner.waitFor(.oldRead)
        await runner.release(.command)
        await runner.release(.freshRead)
        await model.resume()
        #expect(model.editSafety == .poolBusy(count: 2))
        // A filesystem lookup in the old poll can ignore cancellation.
        // Require another automatic read while this one is still blocked.
        try await runner.waitForNextStatus()
        await runner.release(.oldRead)
        #expect(model.editSafety == .poolBusy(count: 2))
    }

    @Test(arguments: [false, true])
    func manualRefreshMakesOneMoreLogAttemptAfterTwoCancelledReads(changeAgain: Bool) async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        let runner = try MutationRunner(cli, paused: false, heldLogs: changeAgain ? 3 : 2)
        let statuses = AsyncStream<Void>.makeStream()
        defer { statuses.continuation.finish() }
        var updates = statuses.stream.makeAsyncIterator()
        let model = QueueViewModel(settings: cli.settings, runner: { runner }, now: {
            statuses.continuation.yield(())
            return Date()
        })
        let initial = Task { await model.poll() }
        await updates.next()
        try await runner.waitFor(.log(1))
        model.selectedJobID = "job-2"
        await runner.release(.log(1))
        try await runner.waitFor(.log(2))
        model.selectedJobID = "job-1"
        model.logTail = 42
        let manual = Task { await model.refresh() }
        // The new status has arrived while the cancelled second read is held.
        await updates.next()
        await runner.release(.log(2))
        if changeAgain {
            try await runner.waitFor(.log(3))
            model.selectedJobID = "job-2"
            await runner.release(.log(3))
        }
        await manual.value
        await initial.value
        #expect(await runner.logIDs == ["job-1", "job-2", "job-1"])
        #expect(await runner.logTails == ["200", "200", "42"])
        #expect(await runner.oldReads == 2)
        if changeAgain {
            #expect(model.selectedJobOutput == .loading)
            await model.poll()
        }
        #expect(model.selectedJobOutput == .captured("live", refreshIssue: nil))
    }

    @Test(arguments: [false, true])
    func linkedWorktreeNeedsStatusAfterTheOriginalResume(disconnect: Bool) async throws {
        let main = try FakeCLI.controlQueue(); defer { main.cleanUp() }
        let linked = main.directory.appendingPathComponent("linked worktree", isDirectory: true)
        try FileManager.default.createDirectory(at: linked, withIntermediateDirectories: true)
        try "gitdir: ../repo dir/.git/worktrees/linked".write(to: linked.appendingPathComponent(".git"),
                                                              atomically: true, encoding: .utf8)
        let linkedSettings = GUISettings(cliPath: main.executable.path, repositoryPath: linked.path)
        let runner = try MutationRunner(main, disconnect: disconnect, sharedQueue: true)
        let model = QueueViewModel(settings: main.settings, runner: { runner })
        await model.poll()
        #expect(model.editSafety == .safeToEdit)
        let action = Task { await model.resume() }
        try await runner.waitFor(.command)
        model.updateSettings(linkedSettings)
        await model.poll()
        #expect(model.snapshot?.worktreePath == linked.path && model.queuedJobs.count == 2)
        #expect(model.actionInFlight && model.editSafety == nil)
        // A second read on the linked worktree started while Resume was
        // still pending. It must not count as the post-command read.
        let stale = Task { await model.poll() }
        try await runner.waitFor(.oldRead)
        await runner.release(.freshRead)
        await runner.release(.command)
        await action.value
        await runner.release(.oldRead)
        await stale.value
        #expect(await runner.commands == [["resume"]])
        #expect(await runner.otherReads == 3)
        #expect(await runner.freshReads == 1)
        #expect(model.settings == linkedSettings && model.snapshot?.worktreePath == linked.path)
        if disconnect {
            #expect(model.connectionError != nil && model.editSafety == nil)
            await model.poll()
        }
        #expect(model.editSafety == .poolBusy(count: 2))
        #expect(model.runningJobs.count == 2 && model.connectionError == nil)
    }

    @Test(arguments: [false, true])
    func switchingDuringACommandRechecksOnlyTheCurrentSettings(returnToOriginal: Bool) async throws {
        let cli = try FakeCLI.controlQueue(); defer { cli.cleanUp() }
        let other = try FakeCLI.controlQueue(); defer { other.cleanUp() }
        let runner = try MutationRunner(cli, refuse: true)
        let model = QueueViewModel(settings: cli.settings, runner: { runner })
        await model.poll()
        let action = Task { await model.resume() }
        try await runner.waitFor(.command)
        model.updateSettings(other.settings)
        await model.poll()
        #expect(model.snapshot?.worktreePath == other.repository.path)
        #expect(model.editSafety == nil && model.queuedJobs.count == 2)
        if returnToOriginal {
            await runner.release(.oldRead)
            model.updateSettings(cli.settings)
            await model.poll()
            #expect(model.editSafety == nil)
            await runner.release(.freshRead)
        }
        await runner.release(.command)
        await action.value
        if returnToOriginal {
            #expect(model.settings == cli.settings)
            #expect(model.editSafety == .poolBusy(count: 2))
            #expect(await runner.freshReads == 1)
            #expect(await runner.otherReads == 1)
        } else {
            #expect(model.settings == other.settings && model.snapshot?.worktreePath == other.repository.path)
            #expect(model.editSafety == .safeToEdit)
            #expect(await runner.freshReads == 0)
            #expect(await runner.otherReads == 2)
        }
        #expect(model.actionError == nil && model.connectionError == nil)
    }
}
