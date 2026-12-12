import Foundation
import Testing
@testable import XQCore

private actor RepositorySwitchRunner: CommandRunning {
    let oldPath: String
    let oldStatus: Data
    let newStatus: Data
    private var started: CheckedContinuation<Void, Never>?
    private var finish: CheckedContinuation<Void, Never>?

    init(oldPath: String, oldStatus: Data, newStatus: Data) {
        self.oldPath = oldPath
        self.oldStatus = oldStatus
        self.newStatus = newStatus
    }

    func run(executable: URL, arguments: [String], workingDirectory: URL, timeout: TimeInterval) async throws -> CommandResult {
        let isOld = workingDirectory.path == oldPath
        if isOld {
            await withCheckedContinuation { continuation in
                finish = continuation
                started?.resume()
                started = nil
            }
        }
        return CommandResult(exitCode: 0, stdout: isOld ? oldStatus : newStatus, stderr: Data(),
                             truncated: false, timedOut: false)
    }

    func waitForOldRead() async {
        if finish != nil { return }
        await withCheckedContinuation { started = $0 }
    }

    func finishOldRead() {
        finish?.resume()
        finish = nil
    }
}

@MainActor
@Suite struct ViewModelTests {
    func mutations(_ cli: FakeCLI) -> [[String]] {
        cli.calls().filter { ["cancel", "pause", "resume"].contains($0.first ?? "") || $0.contains("--apply") }
    }

    // MARK: Active and paused

    @Test func activeQueueShowsRunningQueuedAndLogs() async throws {
        let cli = try FakeCLI.controlQueue(); defer { cli.cleanUp() }
        try cli.setStatus("active")
        try cli.write("Compiling App\nTest Case started\n", as: "logs.txt")
        let model = cli.viewModel()
        model.selectedJobID = "job-1"
        await model.refresh()

        #expect(model.connectionError == nil)
        #expect(model.runningJobs.map(\.id) == ["job-1"])
        #expect(model.queuedJobs.map(\.id) == ["job-2"])
        #expect(model.historyJobs.isEmpty)
        #expect(model.logText == "Compiling App\nTest Case started\n")
        #expect(model.editSafety == .busy(jobID: "job-1", phase: .running))
        #expect(model.canPause && !model.canResume)
        #expect(cli.calls() == [["status", "--json"], ["logs", "job-1", "--tail", "200"]])
    }

    @Test func poolShowsBothActiveJobsAndTargetsTheSelectedJob() async throws {
        let cli = try FakeCLI.controlQueue(); defer { cli.cleanUp() }
        try cli.setStatus("active") { object in
            var jobs = object["jobs"] as! [[String: Any]]
            jobs[1]["phase"] = "running"
            object["jobs"] = jobs
            object["schema_version"] = 2
            object["guarded_abort"] = true
            object["active_job_id"] = nil
            object["active_job_ids"] = ["job-1", "job-2"]
            object["builder"] = ["mode": "dedicated_pool", "path": "/builder", "health": "healthy"]
            object["builders"] = [
                ["id": "slot-1", "path": "/builder", "health": "healthy",
                 "checkout_verified": false, "active_job_id": "job-1"],
                ["id": "slot-2", "path": "/builder-2", "health": "healthy",
                 "checkout_verified": false, "active_job_id": "job-2"]
            ]
        }
        let model = cli.viewModel()
        model.selectedJobID = "job-2"
        await model.refresh()
        #expect(model.runningJobs.map(\.id) == ["job-1", "job-2"])
        #expect(model.editSafety == .poolBusy(count: 2))
        #expect(model.editSafety?.isSafeToEdit == false)
        let selected = try #require(model.selectedJob)
        await model.cancelAction(for: selected)()
        #expect(model.pendingConfirmation?.jobID == "job-2")
        #expect(mutations(cli).isEmpty)
        model.dismissConfirmation()
        model.requestAbortAndPause()
        let confirmation = try #require(model.pendingConfirmation)
        #expect(confirmation.jobID == "job-2")
        await model.confirm(confirmation)
        #expect(mutations(cli) == [["pause", "--abort", "--if-active", "job-2"]])
    }

    @Test func pausedQueueIsSafeToEditAndOffersResume() async throws {
        let cli = try FakeCLI.controlQueue(); defer { cli.cleanUp() }
        try cli.setStatus("paused")
        let model = cli.viewModel()
        await model.refresh()
        #expect(model.editSafety == .safeToEdit)
        #expect(model.canResume && !model.canPause)
        #expect(model.queuedJobs.count == 1, "queued work stays visible while paused")
        await model.resume()
        #expect(cli.calls().contains(["resume"]))
    }

    @Test func pauseSendsPlainPause() async throws {
        let cli = try FakeCLI.controlQueue(); defer { cli.cleanUp() }
        try cli.setStatus("active")
        try cli.setStatus("paused", as: "after-pause.json")
        let model = cli.viewModel()
        await model.refresh()
        await model.pause()
        #expect(cli.calls().contains(["pause"]))
        #expect(model.status?.paused == true)
    }

    @Test func historyJobsAreNewestFirst() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        try cli.setStatus("idle") { object in
            var job = (object["jobs"] as! [[String: Any]])[0]
            var older = job; older["id"] = "job-00"; older["sequence"] = 0
            job["id"] = "job-09"; job["sequence"] = 9
            object["jobs"] = [older, job]
        }
        let model = cli.viewModel()
        await model.refresh()
        #expect(model.historyJobs.map(\.id) == ["job-09", "job-00"])
    }

    // MARK: Stale output

    @Test func staleOutputIsDisplayedButNeverCancels() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        try cli.setStatus("active")
        let model = cli.viewModel()
        await model.refresh()
        let job = try #require(model.activeJob)
        let last = try #require(job.lastOutputAt)

        #expect(Display.freshness(of: job, now: last.addingTimeInterval(5)) == .fresh(age: 5))
        #expect(Display.freshness(of: job, now: last.addingTimeInterval(300)) == .stale(age: 300))
        var silent = job; silent.lastOutputAt = nil
        #expect(Display.freshness(of: silent, now: Date()) == .waitingForFirstOutput)
        var queued = job; queued.phase = .queued
        #expect(Display.freshness(of: queued, now: Date()) == .notApplicable)

        // Repeated refreshes long after the last output: still no control sent.
        for _ in 0..<3 { await model.refresh() }
        #expect(mutations(cli).isEmpty)
    }

    @Test func runTimeAdvancesBetweenPolls() throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        let status = try XQDecoding.decoder().decode(QueueStatus.self, from: cli.fixture("active"))
        let fetched = Date()
        let run = Display.runSeconds(of: status.jobs[0], fetchedAt: fetched, now: fetched.addingTimeInterval(4))
        #expect(run == 19.5)
        let finished = try XQDecoding.decoder().decode(QueueStatus.self, from: cli.fixture("idle")).jobs[0]
        #expect(Display.runSeconds(of: finished, fetchedAt: fetched, now: fetched.addingTimeInterval(99)) == 55)
    }

    // MARK: Main-worktree abort

    func mainActive(_ cli: FakeCLI, guarded: Bool = false) throws {
        try cli.setStatus("active") { object in
            var builder = object["builder"] as! [String: Any]
            builder["mode"] = "main_worktree"; builder["path"] = "/repo"
            object["builder"] = builder
            if guarded { object["guarded_abort"] = true }
        }
        try cli.setStatus("stopping", as: "after-pause-abort.json")
    }

    @Test(arguments: [true, false])
    func mainModeAbortNeedsConfirmationThenShowsStopping(guarded: Bool) async throws {
        let cli = try FakeCLI.controlQueue(); defer { cli.cleanUp() }
        try mainActive(cli, guarded: guarded)
        let model = cli.viewModel()
        await model.refresh()
        #expect(model.isMainWorktree && model.canAbortAndPause)

        model.requestAbortAndPause()
        let dismissed = try #require(model.pendingConfirmation)
        #expect(dismissed.action == (guarded ? .abortAndPause : .abortCurrentAndPause) && dismissed.jobID == "job-1")
        #expect(mutations(cli).isEmpty, "nothing is sent before the user confirms")

        model.dismissConfirmation()
        await model.confirm(dismissed)
        #expect(mutations(cli).isEmpty)

        model.requestAbortAndPause()
        let confirmation = try #require(model.pendingConfirmation)
        await model.confirm(dismissed)
        #expect(model.pendingConfirmation == confirmation)
        async let first: Void = model.confirm(confirmation)
        async let second: Void = model.confirm(confirmation)
        _ = await (first, second)
        let expected = ["pause", "--abort"] + (guarded ? ["--if-active", "job-1"] : [])
        #expect(mutations(cli) == [expected])
        #expect(model.pendingConfirmation == nil)
        #expect(model.editSafety == .stopping(jobID: "job-1"))
        #expect(model.editSafety?.isSafeToEdit == false)
        #expect(model.status?.paused == true && model.queuedJobs.count == 1)
    }

    @Test(arguments: [true, false], [true, false])
    func confirmationRejectsHandoffsDuringPollingAndAtConfirmation(pollBeforeConfirm: Bool, pause: Bool) async throws {
        let cli = try FakeCLI.controlQueue(); defer { cli.cleanUp() }
        try mainActive(cli)
        let model = cli.viewModel()
        await model.refresh()
        if pause { model.requestAbortAndPause() }
        else { await model.cancelAction(for: try #require(model.activeJob))() }
        let displayed = try #require(model.pendingConfirmation)

        try cli.setStatus("active") { status in
            var jobs = status["jobs"] as! [[String: Any]]
            jobs[0]["phase"] = "queued"
            jobs[1]["phase"] = "running"
            status["jobs"] = jobs
            status["active_job_id"] = "job-2"
        }
        if pollBeforeConfirm {
            await model.refresh()
            #expect(model.pendingConfirmation == nil)
        }
        await model.confirm(displayed)
        #expect(model.pendingConfirmation == nil)
        #expect(model.activeJob?.id == "job-2")
        #expect(model.canAbortAndPause)
        #expect(mutations(cli).isEmpty)
    }

    @Test(arguments: [true, false], [true, false])
    func confirmationExpiresOnAChangedRepositoryOrExecutable(changeRepository: Bool, pause: Bool) async throws {
        let cli = try FakeCLI.controlQueue(); defer { cli.cleanUp() }
        let replacement = try FakeCLI.controlQueue(); defer { replacement.cleanUp() }
        try mainActive(cli)
        try mainActive(replacement)
        let model = cli.viewModel()
        await model.refresh()
        if pause { model.requestAbortAndPause() }
        else { await model.cancelAction(for: try #require(model.activeJob))() }
        let original = try #require(model.pendingConfirmation)

        var newSettings = cli.settings
        if changeRepository { newSettings.repositoryPath = replacement.repository.path }
        else { newSettings.cliPath = replacement.executable.path }
        model.updateSettings(newSettings)
        #expect(model.pendingConfirmation == nil)
        await model.refresh()
        #expect(model.activeJob?.id == original.jobID)
        if pause { model.requestAbortAndPause() }
        else { await model.cancelAction(for: try #require(model.activeJob))() }
        let current = try #require(model.pendingConfirmation)
        await model.confirm(original)
        #expect(model.pendingConfirmation == current)
        #expect(mutations(cli).isEmpty && mutations(replacement).isEmpty)
    }

    @Test(arguments: [true, false], [true, false])
    func confirmationStaysExpiredAfterConnectionReturns(pollBeforeConfirm: Bool, pause: Bool) async throws {
        let cli = try FakeCLI.controlQueue(); defer { cli.cleanUp() }
        try mainActive(cli)
        let model = cli.viewModel()
        await model.refresh()
        if pause { model.requestAbortAndPause() }
        else { await model.cancelAction(for: try #require(model.activeJob))() }
        let original = try #require(model.pendingConfirmation)

        try cli.write("queue state is temporarily unavailable\n", as: "fail-status")
        if pollBeforeConfirm { await model.refresh() }
        await model.confirm(original)
        #expect(model.pendingConfirmation == nil)
        #expect(model.connectionError != nil)
        try FileManager.default.removeItem(at: cli.directory.appendingPathComponent("fail-status"))
        await model.refresh()
        #expect(model.canAbortAndPause)
        await model.confirm(original)
        #expect(mutations(cli).isEmpty)
    }

    @Test func guardedAbortRefusalDoesNotFallBackToUnguardedAbort() async throws {
        let cli = try FakeCLI.controlQueue(); defer { cli.cleanUp() }
        try mainActive(cli, guarded: true)
        try cli.write("the active job changed", as: "fail-pause-abort")
        let model = cli.viewModel()
        await model.refresh()
        model.requestAbortAndPause()
        await model.confirm(try #require(model.pendingConfirmation))
        #expect(mutations(cli) == [["pause", "--abort", "--if-active", "job-1"]])
        #expect(model.actionError?.contains("the active job changed") == true)
    }

    @Test(arguments: [true, false])
    func changedAbortCapabilityRequiresNewConfirmation(initiallyGuarded: Bool) async throws {
        let cli = try FakeCLI.controlQueue(); defer { cli.cleanUp() }
        try mainActive(cli, guarded: initiallyGuarded)
        let model = cli.viewModel()
        await model.refresh()
        model.requestAbortAndPause()
        let confirmation = try #require(model.pendingConfirmation)
        try mainActive(cli, guarded: !initiallyGuarded)
        await model.confirm(confirmation)
        #expect(model.pendingConfirmation == nil)
        #expect(mutations(cli).isEmpty)
    }

    @Test func restoringIsDistinctFromSafe() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        try cli.setStatus("stopping") { object in
            var jobs = object["jobs"] as! [[String: Any]]
            jobs[0]["phase"] = "restoring"
            object["jobs"] = jobs
        }
        let model = cli.viewModel()
        await model.refresh()
        #expect(model.editSafety == .restoring(jobID: "job-1"))
        #expect(model.editSafety?.headline.contains("Not safe to edit") == true)
        #expect(!model.canAbortAndPause, "already restoring; nothing left to abort")
    }

    @Test func pausedIdleWithoutVerificationIsNotSafe() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        try cli.setStatus("paused") { $0["ready_to_edit"] = false }
        let model = cli.viewModel()
        await model.refresh()
        #expect(model.editSafety == .awaitingVerification)
    }

    @Test func dedicatedModeKeepsAbortOutOfPrimaryControls() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        try cli.setStatus("active")
        let model = cli.viewModel()
        await model.refresh()
        #expect(model.isDedicated && !model.isMainWorktree)
    }

    @Test func cancellingTheActiveJobAsksFirstButGuardedQueuedJobsDoNot() async throws {
        let cli = try FakeCLI.controlQueue(); defer { cli.cleanUp() }
        try cli.setStatus("active") { $0["guarded_cancel"] = true }
        let model = cli.viewModel()
        await model.refresh()
        let active = try #require(model.activeJob)
        let queued = try #require(model.queuedJobs.first)

        await model.cancelAction(for: active)()
        let confirmation = try #require(model.pendingConfirmation)
        #expect(confirmation.action == .cancelActive && confirmation.jobID == "job-1")
        #expect(mutations(cli).isEmpty)
        await model.confirm(confirmation)
        #expect(mutations(cli) == [["cancel", "job-1"]])

        await model.cancelAction(for: queued)()
        #expect(model.pendingConfirmation == nil)
        #expect(mutations(cli) == [["cancel", "job-1"], ["cancel", "job-2", "--if-queued"]])
    }

    @Test func aDismissedCancelCannotExecuteFromItsOldButton() async throws {
        let cli = try FakeCLI.controlQueue(); defer { cli.cleanUp() }
        try cli.setStatus("active")
        let model = cli.viewModel()
        await model.refresh()
        await model.cancelAction(for: try #require(model.activeJob))()

        let captured = try #require(model.pendingConfirmation)
        model.dismissConfirmation()
        #expect(model.pendingConfirmation == nil)
        await model.confirm(captured)
        #expect(mutations(cli).isEmpty)
    }

    @Test func dismissedConfirmationSendsNothing() async throws {
        let cli = try FakeCLI.controlQueue(); defer { cli.cleanUp() }
        try cli.setStatus("active")
        let model = cli.viewModel()
        await model.refresh()
        await model.cancelAction(for: try #require(model.activeJob))()
        model.dismissConfirmation() // Keep Running / Escape: no confirm call follows
        await model.refresh()
        #expect(mutations(cli).isEmpty)
    }

    @Test func confirmedCancelIgnoresStaleJobAndDuplicateTaps() async throws {
        let cli = try FakeCLI.controlQueue(); defer { cli.cleanUp() }
        try cli.setStatus("active")
        let model = cli.viewModel()
        await model.refresh()
        await model.cancelAction(for: try #require(model.activeJob))()
        let confirmation = try #require(model.pendingConfirmation)
        await model.cancelAction(for: try #require(model.activeJob))()
        #expect(model.pendingConfirmation == confirmation)
        #expect(mutations(cli).isEmpty)

        // Two button Tasks racing: only one cancel reaches the CLI.
        async let first: Void = model.confirm(confirmation)
        async let second: Void = model.confirm(confirmation)
        _ = await (first, second)
        #expect(mutations(cli) == [["cancel", "job-1"]])

        await model.confirm(confirmation)
        #expect(mutations(cli) == [["cancel", "job-1"]])
    }

    @Test func finishedAndRestoringJobsCannotBeCancelled() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        try cli.setStatus("idle")
        let model = cli.viewModel()
        await model.refresh()
        let done = try #require(model.historyJobs.first)
        #expect(!model.canCancel(done))
        await model.cancelAction(for: done)()
        #expect(mutations(cli).isEmpty)
    }

    @Test func controlFailureSurfacesAndKeepsState() async throws {
        let cli = try FakeCLI.controlQueue(); defer { cli.cleanUp() }
        try cli.setStatus("active")
        try cli.write("builder is busy\n", as: "fail-pause")
        let model = cli.viewModel()
        await model.refresh()
        await model.pause()
        #expect(model.actionError?.contains("builder is busy") == true)
        #expect(model.status?.paused == false)
    }

    // MARK: Blocked restore

    @Test func blockedRestoreIsNeverSafeAndShowsReason() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        try cli.setStatus("blocked")
        let model = cli.viewModel()
        await model.refresh()
        guard case .blocked(let reason)? = model.editSafety else { Issue.record("not blocked"); return }
        #expect(reason?.code == "unsafe_restore")
        #expect(model.editSafety?.detail?.contains("xq recover") == true)
        #expect(model.editSafety?.isSafeToEdit == false)
        // A cancelled job and a blocked builder are separate facts.
        #expect(model.historyJobs.first?.outcome == .cancelled)
        #expect(model.status?.builder.health == .blocked)
    }

    @Test func blockedWinsOverReadyToEdit() throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        var status = try XQDecoding.decoder().decode(QueueStatus.self, from: cli.fixture("blocked"))
        status.readyToEdit = true  // contradictory input must still read as unsafe
        #expect(EditSafety(status).isSafeToEdit == false)
    }

    // MARK: Cleanup

    func cleanScenario(_ cli: FakeCLI, mode: String = "dedicated", paused: Bool = true, active: Bool = false) throws {
        try cli.setStatus(active ? "active" : "idle") { object in
            object["paused"] = paused
            object["ready_to_edit"] = paused && !active
            var builder = object["builder"] as! [String: Any]
            builder["mode"] = mode
            object["builder"] = builder
        }
        try cli.write(#"""
        {"schema_version":1,"applied":false,"preview_token":"reviewed","estimated_bytes":3145728,"entries":[
          {"path":"/builders/repo/DerivedData","bytes":2097152,"kind":"derived_data"},
          {"path":"/builders/repo/.build","bytes":1048576,"kind":"build_output"}]}
        """#, as: "clean-preview.json")
        try cli.write(#"""
        {"schema_version":1,"applied":true,"estimated_bytes":3145728,"entries":[
          {"path":"/builders/repo/DerivedData","bytes":2097152}],
         "failures":[{"path":"/builders/repo/.build","message":"in use"}]}
        """#, as: "clean-applied.json")
    }

    @Test func cleanupPreviewDeletesNothingUntilConfirmed() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        try cleanScenario(cli)
        let model = cli.viewModel()
        await model.refresh()
        #expect(model.cleanupUnavailableReason == nil)

        await model.confirmCleanup(model.cleanupSessionID)  // no preview shown yet
        #expect(model.cleanup == .idle)
        #expect(!cli.calls().contains { $0.contains("--apply") })

        await model.previewCleanup()
        guard case .preview(let report) = model.cleanup else { Issue.record("\(model.cleanup)"); return }
        #expect(report.estimatedBytes == 3_145_728 && report.entries.count == 2)
        #expect(Display.bytes(report.estimatedBytes).contains("3"))
        #expect(!cli.calls().contains { $0.contains("--apply") })
        #expect(cli.calls().contains(["clean", "--json"]))

        let previous = model.cleanupSessionID
        model.dismissCleanup()  // user backs out
        #expect(model.cleanup == .idle)
        #expect(!cli.calls().contains { $0.contains("--apply") })

        await model.previewCleanup()
        await model.confirmCleanup(previous)
        #expect(mutations(cli).isEmpty)
        await model.confirmCleanup(model.cleanupSessionID)
        guard case .finished(let done) = model.cleanup else { Issue.record("\(model.cleanup)"); return }
        #expect(done.applied == true && done.failures.map(\.message) == ["in use"])
        #expect(mutations(cli) == [["clean", "--apply", "--if-preview", "reviewed", "--json"]])
    }

    @Test func cleanupRefusedInMainWorktreeWithoutCallingTheCLI() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        try cleanScenario(cli, mode: "main_worktree")
        let model = cli.viewModel()
        await model.refresh()
        #expect(model.cleanupUnavailableReason != nil)
        await model.previewCleanup()
        guard case .failed = model.cleanup else { Issue.record("\(model.cleanup)"); return }
        #expect(!cli.calls().contains { $0.first == "clean" })
    }

    @Test func cleanupRequiresPauseAndIdle() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        try cleanScenario(cli, paused: false)
        let model = cli.viewModel()
        await model.refresh()
        #expect(model.cleanupUnavailableReason == "Pause the queue first.")

        try cleanScenario(cli, paused: true, active: true)
        await model.refresh()
        #expect(model.cleanupUnavailableReason == "Wait for the active job to finish.")
        await model.previewCleanup()
        #expect(!cli.calls().contains { $0.first == "clean" })
    }

    @Test func cleanupCLIRefusalIsShown() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        try cleanScenario(cli)
        try cli.write("maintenance lease unavailable\n", as: "fail-clean")
        let model = cli.viewModel()
        await model.refresh()
        await model.previewCleanup()
        guard case .failed(let message) = model.cleanup else { Issue.record("\(model.cleanup)"); return }
        #expect(message.contains("maintenance lease unavailable"))
    }

    // MARK: Diagnostics and reattach

    @Test func unconfiguredAndUnavailableStatesAreClear() async throws {
        // Nothing chosen at all: the executable is the problem to report first.
        let nothing = QueueViewModel(settings: GUISettings())
        await nothing.refresh()
        #expect(nothing.connectionError == .executableUnavailable(path: "") && nothing.status == nil)
        #expect(nothing.connectionError?.errorDescription?.contains("No xq executable") == true)

        // The bundled xq is there but no repository was chosen: routine setup.
        let model = QueueViewModel(settings: GUISettings(cliPath: "/Applications/XcodeQueue.app/Contents/Helpers/xq", cliSource: .bundled))
        await model.refresh()
        #expect(model.connectionError == .notConfigured && model.status == nil)
        #expect(model.connectionError?.errorDescription == "Choose a repository to get started.")

        let cli = try FakeCLI(); defer { cli.cleanUp() }
        let missing = QueueViewModel(settings: GUISettings(cliPath: "/no/such/xq", repositoryPath: cli.repository.path))
        await missing.refresh()
        #expect(missing.connectionError == .executableUnavailable(path: "/no/such/xq"))
        #expect(missing.connectionError?.errorDescription?.contains("/no/such/xq") == true)

        let noRepo = QueueViewModel(settings: GUISettings(cliPath: cli.executable.path, repositoryPath: "/no/such/repo"))
        await noRepo.refresh()
        #expect(noRepo.connectionError == .repositoryUnavailable(path: "/no/such/repo"))
    }

    @Test func lastKnownStateSurvivesATransientFailure() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        try cli.setStatus("active")
        let model = cli.viewModel()
        await model.refresh()
        try cli.write("database is locked\n", as: "fail-status")
        await model.refresh()
        #expect(model.connectionError != nil)
        #expect(model.activeJob?.id == "job-1", "stale snapshot stays visible")
        try FileManager.default.removeItem(at: cli.directory.appendingPathComponent("fail-status"))
        await model.refresh()
        #expect(model.connectionError == nil)
    }

    @Test func aStaleCheckoutLosesEditClearanceUntilTheNextSuccessfulRead() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        try cli.setStatus("paused")
        let marker = cli.repository.appendingPathComponent(".git")
        let subfolder = cli.repository.appendingPathComponent("Sources")
        try FileManager.default.createDirectory(at: marker, withIntermediateDirectories: false)
        try FileManager.default.createDirectory(at: subfolder, withIntermediateDirectories: false)
        var settings = cli.settings
        settings.repositoryPath = subfolder.path
        let model = QueueViewModel(settings: settings)
        await model.refresh()
        #expect(model.editSafety == .safeToEdit)
        #expect(model.snapshot?.worktreePath == cli.repository.path)

        try FileManager.default.removeItem(at: marker)
        try cli.write("database is locked\n", as: "fail-status")
        await model.refresh()
        let queued = try #require(model.queuedJobs.first)
        #expect(model.editSafety == nil)
        #expect(model.snapshot?.worktreePath == cli.repository.path)
        await model.cancelAction(for: queued)()
        #expect(mutations(cli).isEmpty)

        try FileManager.default.removeItem(at: cli.directory.appendingPathComponent("fail-status"))
        try FileManager.default.createDirectory(at: marker, withIntermediateDirectories: false)
        await model.refresh()
        #expect(model.editSafety == .safeToEdit)
        #expect(model.canCancel(queued))
    }

    @Test func queueDiagnosticsOfferRepairAndKeepOriginalDetails() {
        let invalid = "xq status: not a Git worktree: /tmp/plain folder. Run this command from a Git working directory"
        let diagnostic = QueueDiagnostic(error: .commandFailed(command: "status", exitCode: 1, stderr: invalid))
        #expect(diagnostic.repair == .chooseRepository)
        #expect(diagnostic.details.contains(invalid))
        #expect(QueueDiagnostic(error: .repositoryUnavailable(path: "/missing")).repair == .chooseRepository)
        #expect(QueueDiagnostic(error: .executableUnavailable(path: "/xq")).repair == .settings)

        let stateError = "xq status: state is missing. Run xq init only after recovery"
        let other = QueueDiagnostic(error: .commandFailed(command: "status", exitCode: 1, stderr: stateError))
        #expect(other.repair == .retry)
        #expect(other.details.contains(stateError))
    }

    @Test func switchingRepositoryDiscardsTheOldQueueReadAndSelection() async throws {
        let old = try FakeCLI(); defer { old.cleanUp() }
        let new = try FakeCLI(); defer { new.cleanUp() }
        let runner = RepositorySwitchRunner(
            oldPath: old.repository.path, oldStatus: try old.fixture("active"), newStatus: try new.fixture("paused"))
        let model = QueueViewModel(settings: old.settings, runner: { runner })
        model.selectedJobID = "job-1"
        let oldRead = Task { await model.refresh() }
        await runner.waitForOldRead()

        model.updateSettings(new.settings)
        #expect(model.selectedJobID == nil)
        await runner.finishOldRead()
        await oldRead.value
        #expect(model.snapshot?.worktreePath != old.repository.path)
        for _ in 0..<100 where model.snapshot == nil { try await Task.sleep(for: .milliseconds(10)) }
        #expect(model.snapshot?.worktreePath == new.repository.path)
        #expect(model.editSafety == .safeToEdit)
    }

    /// Closing and reopening the GUI mid-job: a fresh view model with nothing
    /// but the settings reads the same state and sends no control command.
    @Test func reopenedGUIReattachesWithoutTouchingTheJob() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        try cli.setStatus("active")
        try cli.write("running\n", as: "logs.txt")

        let first = cli.viewModel()
        first.selectedJobID = "job-1"
        await first.refresh()
        first.stopPolling()  // window closed

        let second = cli.viewModel()  // window reopened
        second.selectedJobID = "job-1"
        await second.refresh()

        #expect(second.status == first.status)
        #expect(second.logText == first.logText)
        #expect(mutations(cli).isEmpty)
        let readOnly = Set(["status", "logs"])
        #expect(cli.calls().allSatisfy { readOnly.contains($0.first ?? "") })
    }

    @Test func selectionFallsBackToTheActiveJobWhenTheSelectedJobDisappears() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        try cli.setStatus("active")
        let model = cli.viewModel()
        model.selectedJobID = "job-gone"
        await model.refresh()
        #expect(model.selectedJobID == "job-1")
        #expect(cli.calls().filter { $0.first == "logs" } == [["logs", "job-1", "--tail", "200"]])
    }

    @Test func selectsTheActiveJobAsItAppearsAndKeepsAManualSelection() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        try cli.setStatus("idle") { $0["jobs"] = [] }
        let model = cli.viewModel()
        await model.refresh()
        #expect(model.selectedJobID == nil)

        try cli.setStatus("active")
        await model.refresh()
        #expect(model.selectedJobID == "job-1")
        model.selectedJobID = "job-2"
        await model.refresh()
        #expect(model.selectedJobID == "job-2")

        try cli.setStatus("paused") { $0["active_job_id"] = "missing" }
        await model.refresh()
        #expect(model.selectedJobID == "job-2")
        model.selectedJobID = nil
        await model.refresh()
        #expect(model.selectedJobID == nil)
        #expect(cli.calls().allSatisfy { !$0.contains("missing") })
    }

    @Test func outputDistinguishesMissingLogsAndDisconnectionFromLoading() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        try cli.setStatus("active") { object in
            var jobs = object["jobs"] as! [[String: Any]]
            jobs[0].removeValue(forKey: "last_output_at")
            object["jobs"] = jobs
        }
        let missing = "xq logs: job log is unavailable. Check xq status job-1 for the job phase and diagnostics\n"
        try cli.write(missing, as: "fail-logs")
        let model = cli.viewModel()
        await model.refresh()
        #expect(model.selectedJobOutput == .waitingForOutput)
        model.selectedJobID = "job-2"
        #expect(model.selectedJobOutput == .loading)
        await model.refresh()
        #expect(model.selectedJobOutput == .waitingToStart)

        model.selectedJobID = "job-1"
        try FileManager.default.removeItem(at: cli.directory.appendingPathComponent("fail-logs"))
        try cli.write("first line\n", as: "logs.txt")
        await model.refresh()
        #expect(model.selectedJobOutput == .captured("first line\n", refreshIssue: nil))
        try cli.write("cannot read log file\n", as: "fail-logs")
        await model.refresh()
        guard case .captured("first line\n", .some(let logIssue)) = model.selectedJobOutput else {
            Issue.record("Existing output should remain when a log read fails"); return
        }
        #expect(logIssue.contains("cannot read log file"))

        try cli.write("database is locked\n", as: "fail-status")
        await model.refresh()
        guard case .captured("first line\n", .some(_)) = model.selectedJobOutput else {
            Issue.record("Existing output should remain when the queue disconnects"); return
        }
        model.selectedJobID = "job-2"
        guard case .unavailable = model.selectedJobOutput else {
            Issue.record("A different disconnected job should immediately show output as unavailable"); return
        }

        try FileManager.default.removeItem(at: cli.directory.appendingPathComponent("fail-status"))
        try FileManager.default.removeItem(at: cli.directory.appendingPathComponent("fail-logs"))
        try cli.setStatus("idle")
        try cli.write("", as: "logs.txt")
        model.selectedJobID = "job-1"
        await model.refresh()
        #expect(model.selectedJobOutput == .empty)
    }

    @Test func pollingRefreshesUntilStopped() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        try cli.setStatus("active")
        let model = cli.viewModel()
        model.pollInterval = .milliseconds(50)
        model.startPolling()
        // Poll for the expectation instead of a fixed sleep: the first
        // process launch can take longer than the interval on a busy machine.
        for _ in 0..<100 where cli.calls().count < 2 { try await Task.sleep(for: .milliseconds(50)) }
        model.stopPolling()
        try await Task.sleep(for: .milliseconds(150)) // let an in-flight refresh settle
        let count = cli.calls().count
        #expect(count >= 2)
        try await Task.sleep(for: .milliseconds(200))
        #expect(cli.calls().count <= count + 1)
    }

    @Test func commandLineRenderingIsDisplayOnlyAndQuotesSpaces() {
        #expect(Display.commandLine(["xcodebuild", "-scheme", "Team App", ""]) == #"xcodebuild -scheme "Team App" """#)
    }

    // MARK: Main window screens

    @Test func aFreshLaunchWithNoRepositoryIsAnEmptyStateWithoutADiagnostic() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        let model = QueueViewModel(settings: GUISettings(cliPath: cli.executable.path, cliSource: .bundled))
        #expect(model.screen == .reading, "before the first read")
        await model.refresh()
        #expect(model.screen == .needsSetup(.noRepository))
        #expect(model.diagnosticError == nil, "routine setup is no amber bar")
        #expect(cli.calls().isEmpty, "xq is not even started without a repository")
        #expect(QueueScreen.SetupReason.noRepository.message.contains("Nothing changes until you confirm"))
    }

    @Test func aRepositoryWithoutABuilderIsAnEmptyStateNotAnError() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        try cli.write("xq status: builder is not registered: \"/tmp/builder.json\". Run xq init in this repository\n", as: "fail-status")
        let model = cli.viewModel()
        await model.refresh()
        #expect(model.screen == .needsSetup(.noBuilder))
        #expect(model.diagnosticError == nil)
        #expect(model.connectionError?.isUnregisteredRepository == true, "the cause is still known")
    }

    @Test(arguments: [
        "xq status: unsafe queue state: The file was left unchanged. Run xq doctor, confirm no build process is still running, then restore the file from a backup or move it aside and run xq init. Moving it aside discards queue history and recovery evidence.",
        "xq status: queue state is missing: /tmp/state.json; run xq init",
    ])
    func damagedQueueStateIsNotFirstTimeSetup(message: String) async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        try cli.write(message + "\n", as: "fail-status")
        let model = cli.viewModel()
        await model.refresh()
        let expected = XQError.commandFailed(command: "status", exitCode: 1, stderr: message)
        #expect(model.screen == .unavailable(expected))
        #expect(model.diagnosticError == expected)
    }

    @Test func genuineFailuresStayDiagnosticsWithAndWithoutAQueue() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        // No snapshot: every real problem is unavailable, never routine setup.
        let missingExecutable = QueueViewModel(settings: GUISettings(cliPath: "/no/such/xq", repositoryPath: cli.repository.path, cliSource: .bundled))
        await missingExecutable.refresh()
        #expect(missingExecutable.screen == .unavailable(.executableUnavailable(path: "/no/such/xq")))
        #expect(missingExecutable.diagnosticError == missingExecutable.connectionError)

        let missingRepo = QueueViewModel(settings: GUISettings(cliPath: cli.executable.path, repositoryPath: "/no/such/repo"))
        await missingRepo.refresh()
        #expect(missingRepo.screen == .unavailable(.repositoryUnavailable(path: "/no/such/repo")))

        try cli.write("lock held by another process\n", as: "fail-status")
        let failing = cli.viewModel()
        await failing.refresh()
        guard case .unavailable(.commandFailed) = failing.screen else { Issue.record("\(failing.screen)"); return }
        #expect(failing.diagnosticError != nil)

        // A last-known queue stays on screen with the diagnostic, even for an
        // error that would be routine setup on a fresh launch.
        try cli.setStatus("idle", as: "status.json")
        try FileManager.default.removeItem(at: cli.directory.appendingPathComponent("fail-status"))
        let withQueue = cli.viewModel()
        await withQueue.refresh()
        #expect(withQueue.screen == .queue && withQueue.diagnosticError == nil)
        try cli.write("builder is not registered. Run xq init in this repository\n", as: "fail-status")
        await withQueue.refresh()
        #expect(withQueue.screen == .queue && withQueue.snapshot != nil)
        #expect(withQueue.diagnosticError?.isUnregisteredRepository == true, "a queue that stopped answering is a real change")
        try cli.write("lock held by another process\n", as: "fail-status")
        await withQueue.refresh()
        #expect(withQueue.screen == .queue && withQueue.diagnosticError != nil)
    }

    @Test func choosingARepositoryLeavesTheEmptyStateAtOnce() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        try cli.setStatus("idle")
        let model = QueueViewModel(settings: GUISettings(cliPath: cli.executable.path, cliSource: .bundled))
        await model.refresh()
        #expect(model.screen == .needsSetup(.noRepository))
        model.updateSettings(cli.settings)
        #expect(model.screen == .reading)
        await model.refresh()
        #expect(model.screen == .queue)
    }
}
