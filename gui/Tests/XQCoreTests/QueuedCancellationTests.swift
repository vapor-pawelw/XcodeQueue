import Foundation
import Testing
@testable import XQCore

extension FakeCLI {
    /// Like an initialized xq repository, a controllable queue has a Git marker.
    static func controlQueue() throws -> FakeCLI {
        let cli = try FakeCLI()
        try FileManager.default.createDirectory(at: cli.repository.appendingPathComponent(".git"),
                                                withIntermediateDirectories: false)
        return cli
    }
}

/// Hold an already-read response across a cancellation, poll or switch.
private actor DelayedResponse: CommandRunning {
    enum Delay { case secondStatus, cancel }
    let delay: Delay
    private var reads = 0
    private var started: CheckedContinuation<Void, Never>?
    private var release: CheckedContinuation<Void, Never>?

    init(_ delay: Delay = .secondStatus) { self.delay = delay }

    func run(executable: URL, arguments: [String], workingDirectory: URL, timeout: TimeInterval) async throws -> CommandResult {
        let result = try await ProcessCommandRunner().run(
            executable: executable, arguments: arguments, workingDirectory: workingDirectory, timeout: timeout)
        let isStatus = arguments == ["status", "--json"]
        if isStatus { reads += 1 }
        if (delay == .secondStatus && isStatus && reads == 2) || (delay == .cancel && arguments.first == "cancel") {
            await withCheckedContinuation { continuation in
                release = continuation
                started?.resume()
                started = nil
            }
        }
        return result
    }

    func waitForRead() async {
        if release == nil { await withCheckedContinuation { started = $0 } }
    }

    func finishRead() {
        release?.resume()
        release = nil
    }
}

@MainActor
@Suite struct QueuedCancellationTests {
    private func cancellations(_ cli: FakeCLI) -> [[String]] {
        cli.calls().filter { $0.first == "cancel" }
    }

    private func waiting(_ cli: FakeCLI, guarded: Bool = true) throws {
        try cli.setStatus("paused") { status in
            status["guarded_cancel"] = guarded
            if guarded {
                var jobs = status["jobs"] as! [[String: Any]]
                jobs[0]["control_token"] = "admission-2"
                status["jobs"] = jobs
            }
        }
    }

    private func started(_ cli: FakeCLI, token: String? = nil) throws {
        try cli.setStatus("paused") { status in
            var jobs = status["jobs"] as! [[String: Any]]
            jobs[0]["phase"] = "staging"
            jobs[0]["control_token"] = token
            status["jobs"] = jobs
            status["active_job_id"] = "job-2"
            status["guarded_cancel"] = true
            status["paused"] = false
            status["ready_to_edit"] = false
        }
    }

    @Test(arguments: [true, false])
    func refusalRefreshesEvenWhenAPreviousPollIsInFlight(guarded: Bool) async throws {
        let cli = try FakeCLI.controlQueue(); defer { cli.cleanUp() }
        try waiting(cli, guarded: guarded)
        try cli.write("job-2 is no longer queued", as: "fail-cancel")
        let runner = DelayedResponse()
        let model = QueueViewModel(settings: cli.settings, runner: { runner })
        await model.refresh()
        let cancel = model.cancelAction(for: try #require(model.queuedJobs.first))
        let poll = Task { await model.refresh() }
        await runner.waitForRead()
        try started(cli, token: guarded ? "admission-2" : nil)
        await cancel()
        if !guarded { await model.confirm(try #require(model.pendingConfirmation)) }
        await runner.finishRead()
        await poll.value
        for _ in 0..<200 where model.isRefreshing || model.activeJob == nil {
            try await Task.sleep(for: .milliseconds(10))
        }
        #expect(model.activeJob?.phase == .staging)
        #expect(model.actionErrorTitle.contains("job-2 started"))
        #expect(model.actionError != nil)
        #expect(model.pendingConfirmation == nil)
        let expected = guarded ? [["cancel", "job-2", "--if-queued", "--if-job", "admission-2"]] : []
        #expect(cancellations(cli) == expected)

        // A fresh user decision is necessary even if a stale menu item is used again.
        await cancel()
        #expect(model.pendingConfirmation?.action == .cancelActive)
        #expect(cancellations(cli) == expected)
    }

    @Test func anActiveRowCannotBecomeAOneClickCancelAfterRequeue() async throws {
        let cli = try FakeCLI.controlQueue(); defer { cli.cleanUp() }
        try started(cli)
        let model = cli.viewModel()
        await model.refresh()
        let cancel = model.cancelAction(for: try #require(model.activeJob))
        try cli.setStatus("paused") { $0["guarded_cancel"] = true }
        await model.refresh()
        await cancel()
        #expect(cancellations(cli).isEmpty)
    }

    @Test(arguments: [false, true])
    func missingOrFalseCapabilityRequiresExplicitConsent(explicitFalse: Bool) async throws {
        let cli = try FakeCLI.controlQueue(); defer { cli.cleanUp() }
        try cli.setStatus("paused") {
            $0["guarded_abort"] = true
            if explicitFalse { $0["guarded_cancel"] = false }
        }
        let model = cli.viewModel()
        await model.refresh()
        let cancel = model.cancelAction(for: try #require(model.queuedJobs.first))
        await cancel()
        let dismissed = try #require(model.pendingConfirmation)
        #expect(dismissed.action == .cancelQueuedWithoutGuard)
        model.dismissConfirmation()
        await model.confirm(dismissed)
        #expect(cancellations(cli).isEmpty)

        await cancel()
        let confirmation = try #require(model.pendingConfirmation)
        try cli.setStatus("paused") { $0["guarded_cancel"] = true }
        await model.confirm(confirmation)
        #expect(model.pendingConfirmation == nil)
        #expect(cancellations(cli).isEmpty)
    }

    @Test func unsupportedFlagDoesNotRetryUnguarded() async throws {
        let cli = try FakeCLI.controlQueue(); defer { cli.cleanUp() }
        try waiting(cli)
        let model = cli.viewModel()
        await model.refresh()
        let cancel = model.cancelAction(for: try #require(model.queuedJobs.first))
        try cli.setStatus("paused")
        try cli.write("unknown flag --if-job", as: "fail-cancel")
        await cancel()
        #expect(model.actionError?.contains("unknown flag") == true)
        #expect(model.pendingConfirmation == nil)
        #expect(model.status?.guardedCancel == nil)
        #expect(cancellations(cli) == [["cancel", "job-2", "--if-queued", "--if-job", "admission-2"]])
    }

    @Test func phaseOnlyGuardRechecksAdmissionAndDoesNotDowngrade() async throws {
        let cli = try FakeCLI.controlQueue(); defer { cli.cleanUp() }
        try cli.setStatus("paused") { $0["guarded_cancel"] = true }
        let model = cli.viewModel()
        await model.refresh()
        let cancel = model.cancelAction(for: try #require(model.queuedJobs.first))
        try cli.setStatus("paused") { status in
            status["guarded_cancel"] = true
            var jobs = status["jobs"] as! [[String: Any]]
            jobs[0]["admitted_at"] = "2026-01-16T10:00:10Z"
            status["jobs"] = jobs
        }
        await cancel()
        #expect(model.actionError != nil && cancellations(cli).isEmpty)
        let current = model.cancelAction(for: try #require(model.queuedJobs.first))
        try cli.setStatus("paused")
        await current()
        #expect(model.actionError != nil && cancellations(cli).isEmpty)
    }

    @Test func confirmationDoesNotTransferToAReusedReference() async throws {
        let cli = try FakeCLI.controlQueue(); defer { cli.cleanUp() }
        try cli.setStatus("paused")
        let model = cli.viewModel()
        await model.refresh()
        await model.cancelAction(for: try #require(model.queuedJobs.first))()
        let confirmation = try #require(model.pendingConfirmation)
        try cli.setStatus("paused") { status in
            var jobs = status["jobs"] as! [[String: Any]]
            jobs[0]["admitted_at"] = "2026-01-16T10:00:10Z"
            status["jobs"] = jobs
        }
        await model.confirm(confirmation)
        #expect(model.pendingConfirmation == nil)
        #expect(cancellations(cli).isEmpty)
    }

    @Test(arguments: [true, false], [true, false])
    func capturedControlsExpireAcrossConnections(guarded: Bool, switchRepository: Bool) async throws {
        let cli = try FakeCLI.controlQueue(); defer { cli.cleanUp() }
        let other = try FakeCLI.controlQueue(); defer { other.cleanUp() }
        // The two repositories deliberately return identical jobs.
        for queue in [cli, other] { try queue.setStatus("paused") { $0["guarded_cancel"] = guarded } }
        let model = cli.viewModel()
        await model.refresh()
        let cancel = model.cancelAction(for: try #require(model.queuedJobs.first))
        if !guarded { await cancel() }
        let pending = model.pendingConfirmation
        if switchRepository {
            model.updateSettings(other.settings)
        } else {
            try cli.write("queue disconnected", as: "fail-status")
            await model.refresh()
            #expect(model.connectionError != nil)
            await cancel()
            try FileManager.default.removeItem(at: cli.directory.appendingPathComponent("fail-status"))
        }
        await model.refresh()
        #expect(model.queuedJobs.first?.id == "job-2" && model.connectionError == nil)
        await cancel()
        if let pending { await model.confirm(pending) }
        #expect(model.pendingConfirmation == nil)
        #expect(cancellations(cli).isEmpty && cancellations(other).isEmpty)
    }

    @Test func switchDuringLegacyConfirmationCheckSendsNothing() async throws {
        let cli = try FakeCLI.controlQueue(); defer { cli.cleanUp() }
        let other = try FakeCLI.controlQueue(); defer { other.cleanUp() }
        try cli.setStatus("paused")
        try other.setStatus("paused")
        let runner = DelayedResponse()
        let model = QueueViewModel(settings: cli.settings, runner: { runner })
        await model.refresh()
        await model.cancelAction(for: try #require(model.queuedJobs.first))()
        let confirmation = try #require(model.pendingConfirmation)
        let confirm = Task { await model.confirm(confirmation) }
        await runner.waitForRead()
        model.updateSettings(other.settings)
        await model.refresh()
        await runner.finishRead()
        await confirm.value
        #expect(model.pendingConfirmation == nil)
        #expect(cancellations(cli).isEmpty && cancellations(other).isEmpty)
    }

    @Test(arguments: [true, false])
    func redirectBetweenDisplayAndClickCannotTargetAnotherQueue(nested: Bool) async throws {
        let cli = try FakeCLI.controlQueue(); defer { cli.cleanUp() }
        let other = try FakeCLI.controlQueue(); defer { other.cleanUp() }
        let fm = FileManager.default
        let link = cli.directory.appendingPathComponent("current")
        try fm.createSymbolicLink(at: link, withDestinationURL: cli.repository)
        if nested {
            try fm.createDirectory(at: cli.directory.appendingPathComponent(".git"), withIntermediateDirectories: false)
        }
        try waiting(cli)
        var settings = cli.settings
        settings.repositoryPath = link.path
        let model = QueueViewModel(settings: settings)
        await model.refresh()
        let cancel = model.cancelAction(for: try #require(model.queuedJobs.first))
        if nested {
            try fm.removeItem(at: cli.repository.appendingPathComponent(".git"))
        } else {
            try fm.removeItem(at: link)
            try fm.createSymbolicLink(at: link, withDestinationURL: other.repository)
        }
        await cancel()
        #expect(model.actionError?.contains("repository changed") == true)
        #expect(cancellations(cli).isEmpty)
        await cancel() // Even identical job data from the new root cannot reauthorize this button.
        #expect(cancellations(cli).isEmpty)
    }

    @Test(arguments: [true, false])
    func legacyConfirmationRechecksLogicalPathAfterReadingFromCanonicalRoot(abort: Bool) async throws {
        let cli = try FakeCLI.controlQueue(); defer { cli.cleanUp() }
        let other = try FakeCLI.controlQueue(); defer { other.cleanUp() }
        let fm = FileManager.default
        let link = cli.directory.appendingPathComponent("current")
        let subfolder = cli.repository.appendingPathComponent("app")
        try fm.createDirectory(at: subfolder, withIntermediateDirectories: false)
        try fm.createSymbolicLink(at: link, withDestinationURL: subfolder)
        try cli.setStatus(abort ? "active" : "paused") { $0["guarded_abort"] = true }
        var settings = cli.settings
        settings.repositoryPath = link.path
        let runner = DelayedResponse()
        let model = QueueViewModel(settings: settings, runner: { runner })
        await model.refresh()
        if abort { model.requestAbortAndPause() }
        else { await model.cancelAction(for: try #require(model.queuedJobs.first))() }
        let confirmation = try #require(model.pendingConfirmation)
        let confirm = Task { await model.confirm(confirmation) }
        await runner.waitForRead()
        let cwd = cli.cwds().last.map { URL(fileURLWithPath: $0).resolvingSymlinksInPath().path }
        #expect(cwd == cli.repository.resolvingSymlinksInPath().path)
        try fm.removeItem(at: link)
        try fm.createSymbolicLink(at: link, withDestinationURL: other.repository)
        await runner.finishRead()
        await confirm.value
        #expect(model.pendingConfirmation == nil)
        #expect(model.actionError?.contains("repository changed") == true)
        #expect(!cli.calls().contains { $0.first == "cancel" || $0.first == "pause" })
    }

    @Test(arguments: [true, false])
    func controlTokenCannotBeReplacedOrDroppedDuringConfirmation(abort: Bool) async throws {
        let cli = try FakeCLI.controlQueue(); defer { cli.cleanUp() }
        func serve(_ token: String?) throws {
            try cli.setStatus("active") { status in
                status["guarded_abort"] = true
                status["guarded_cancel"] = true
                var jobs = status["jobs"] as! [[String: Any]]
                jobs[0]["control_token"] = token
                jobs[1]["control_token"] = token
                status["jobs"] = jobs
            }
        }
        let model = cli.viewModel()
        for token in ["different", nil] {
            try serve("original")
            await model.refresh()
            let cancel = model.cancelAction(for: try #require(model.queuedJobs.first))
            if abort { model.requestAbortAndPause() }
            else { await model.cancelAction(for: try #require(model.activeJob))() }
            let confirmation = try #require(model.pendingConfirmation)
            try serve(token)
            await model.confirm(confirmation)
            #expect(model.pendingConfirmation == nil)
            await cancel()
            #expect(!cli.calls().contains { $0.first == "cancel" || $0.first == "pause" })
        }
    }

    @Test(arguments: [true, false])
    func commandRefusalSurvivesRecoveredPollOnlyForTheOriginalTarget(switchQueue: Bool) async throws {
        let cli = try FakeCLI.controlQueue(); defer { cli.cleanUp() }
        let other = try FakeCLI.controlQueue(); defer { other.cleanUp() }
        try waiting(cli)
        try cli.write("job-2 is no longer queued", as: "fail-cancel")
        let runner = DelayedResponse(.cancel)
        let model = QueueViewModel(settings: cli.settings, runner: { runner })
        await model.refresh()
        let cancel = model.cancelAction(for: try #require(model.queuedJobs.first))
        let pending = Task { await cancel() }
        await runner.waitForRead()
        if switchQueue {
            try started(other, token: "admission-2")
            model.updateSettings(other.settings)
        } else {
            try cli.write("temporary failure", as: "fail-status")
            if model.isRefreshing {
                // A poll serialized behind this command needs the result first.
                await runner.finishRead()
                await pending.value
            } else {
                await model.refresh()
            }
            #expect(model.connectionError != nil)
            try FileManager.default.removeItem(at: cli.directory.appendingPathComponent("fail-status"))
            try started(cli, token: "admission-2")
        }
        await model.refresh()
        #expect(model.connectionError == nil && model.activeJob?.phase == .staging)
        await runner.finishRead()
        await pending.value
        if switchQueue {
            #expect(model.actionError == nil)
        } else {
            #expect(model.actionError?.contains("no longer queued") == true)
            #expect(model.actionErrorTitle.contains("job-2 started"))
        }
        #expect(cancellations(cli).count == 1 && cancellations(other).isEmpty)
    }
}
