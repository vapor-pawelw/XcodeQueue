import Foundation
import Testing
@testable import XQCore

/// Hold one already-read status response across a cancellation or a switch.
private actor DelayedStatus: CommandRunning {
    private var reads = 0
    private var started: CheckedContinuation<Void, Never>?
    private var release: CheckedContinuation<Void, Never>?

    func run(executable: URL, arguments: [String], workingDirectory: URL, timeout: TimeInterval) async throws -> CommandResult {
        let result = try await ProcessCommandRunner().run(
            executable: executable, arguments: arguments, workingDirectory: workingDirectory, timeout: timeout)
        if arguments == ["status", "--json"] {
            reads += 1
            if reads == 2 {
                await withCheckedContinuation { continuation in
                    release = continuation
                    started?.resume()
                    started = nil
                }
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

    private func started(_ cli: FakeCLI) throws {
        try cli.setStatus("paused") { status in
            var jobs = status["jobs"] as! [[String: Any]]
            jobs[0]["phase"] = "staging"
            status["jobs"] = jobs
            status["active_job_id"] = "job-2"
            status["guarded_cancel"] = true
            status["paused"] = false
            status["ready_to_edit"] = false
        }
    }

    @Test(arguments: [true, false])
    func refusalRefreshesEvenWhenAPreviousPollIsInFlight(guarded: Bool) async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        try cli.setStatus("paused") { $0["guarded_cancel"] = guarded }
        try cli.write("job-2 is no longer queued", as: "fail-cancel")
        let runner = DelayedStatus()
        let model = QueueViewModel(settings: cli.settings, runner: { runner })
        await model.refresh()
        let cancel = model.cancelAction(for: try #require(model.queuedJobs.first))
        let poll = Task { await model.refresh() }
        await runner.waitForRead()
        try started(cli)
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
        let expected = guarded ? [["cancel", "job-2", "--if-queued"]] : []
        #expect(cancellations(cli) == expected)

        // A fresh user decision is necessary even if a stale menu item is used again.
        await cancel()
        #expect(model.pendingConfirmation?.action == .cancelActive)
        #expect(cancellations(cli) == expected)
    }

    @Test func anActiveRowCannotBecomeAOneClickCancelAfterRequeue() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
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
        let cli = try FakeCLI(); defer { cli.cleanUp() }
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
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        try cli.setStatus("paused") { $0["guarded_cancel"] = true }
        let model = cli.viewModel()
        await model.refresh()
        let cancel = model.cancelAction(for: try #require(model.queuedJobs.first))
        try cli.setStatus("paused")
        try cli.write("unknown flag --if-queued", as: "fail-cancel")
        await cancel()
        #expect(model.actionError?.contains("unknown flag") == true)
        #expect(model.pendingConfirmation == nil)
        #expect(model.status?.guardedCancel == nil)
        #expect(cancellations(cli) == [["cancel", "job-2", "--if-queued"]])
    }

    @Test func confirmationDoesNotTransferToAReusedReference() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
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
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        let other = try FakeCLI(); defer { other.cleanUp() }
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
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        let other = try FakeCLI(); defer { other.cleanUp() }
        try cli.setStatus("paused")
        try other.setStatus("paused")
        let runner = DelayedStatus()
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
}
