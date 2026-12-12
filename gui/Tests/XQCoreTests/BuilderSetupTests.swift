import Foundation
import Testing
@testable import XQCore

private extension FakeCLI {
    func setPoolStatus(as file: String = "status.json", paused: Bool = false,
                       transform: (inout [String: Any]) -> Void = { _ in }) throws {
        let current = try XQDecoding.decoder().decode(QueueStatus.self, from: fixture("idle"))
        try setStatus("idle", as: file) { object in
            object["schema_version"] = 2
            object["paused"] = paused
            object["ready_to_edit"] = paused
            object["builder"] = ["mode": "dedicated_pool", "path": current.builder.path, "health": "healthy"]
            object["builders"] = [
                ["id": "slot-1", "path": current.builder.path, "health": "healthy", "checkout_verified": true],
                ["id": "slot-2", "path": "/builder-2", "health": "healthy", "checkout_verified": true],
            ]
            transform(&object)
        }
    }

    func setPausedDedicated() throws {
        let current = try XQDecoding.decoder().decode(QueueStatus.self, from: fixture("idle"))
        try setStatus("paused") { object in
            object["builder"] = ["mode": "dedicated", "path": current.builder.path, "health": "healthy"]
        }
    }
}

@MainActor
@Suite struct BuilderSetupTests {
    @Test func freshPoolIsExplicitAndNavigationIsReadOnly() async throws {
        let flow = try SetupFixture(); defer { flow.cleanUp() }
        let setup = flow.model()
        setup.installTerminalCommand = false
        await setup.checkQueue()
        #expect(setup.builderChoice == .dedicated)
        #expect(setup.existingQueueSettings == nil)
        setup.builderChoice = .pool
        setup.goForward(); setup.goBack(); setup.go(to: .review)
        setup.handleScroll(.init(fingerDeltaX: 120, phase: .began))
        #expect(setup.builderChoice == .pool && setup.canConfirm)
        let action = try #require(setup.plannedActions.first)
        #expect(action.title == "Create two dedicated builders")
        let detail = action.details.joined(separator: " ")
        for text in ["xq init --builder-pool --if-unregistered", "--isolated", "extra disk space", "existing worktrees"] {
            #expect(detail.contains(text))
        }
        #expect(flow.cli.calls() == [["status", "--json"]] && flow.homeIsEmpty)
        try flow.cli.setPoolStatus(as: "after-init.json")
        await setup.confirm()
        #expect(flow.cli.calls() == [
            ["status", "--json"], ["status", "--json"], ["init", "--builder-pool", "--if-unregistered"], ["status", "--json"],
        ])
        #expect(setup.registration == .registered(.pool) && setup.queueSetupError == nil)
        #expect(setup.plannedActions.isEmpty && !setup.canConfirm && flow.homeIsEmpty)
    }

    @Test func upgradeKeepsQueuedJobsAndRequiresPauseEvenForAnEmptyQueue() async throws {
        let flow = try SetupFixture(registered: true); defer { flow.cleanUp() }
        try flow.cli.setStatus("idle") { $0["jobs"] = [] }
        let setup = flow.model()
        setup.selectedClients = [.codex]
        await setup.checkQueue()
        #expect(setup.builderChoice == .dedicated)
        #expect(setup.plannedActions.map(\.kind) == [.agent(.codex), .terminal])
        setup.builderChoice = .pool
        #expect(setup.builderRefusal?.contains("xq pause") == true && !setup.canConfirm)
        #expect(setup.existingQueueSettings == flow.cli.settings, "open a queue even with a pending upgrade and optional installs")
        await setup.confirm()
        #expect(flow.cli.calls() == [["status", "--json"]] && flow.homeIsEmpty)

        try flow.cli.setPausedDedicated()
        await setup.checkQueue()
        #expect(setup.builderChoice == .pool && setup.canConfirm)
        let action = try #require(setup.plannedActions.first)
        #expect(action.title == "Add a second dedicated builder")
        #expect(action.details.first?.contains("xq init --builder-pool --if-paused-single") == true)
        #expect(action.details.first?.contains("history and queued jobs") == true)
        #expect(action.details.first?.contains("stays paused") == true)
        setup.selectedClients = []
        setup.installTerminalCommand = false
        try flow.cli.setPoolStatus(as: "after-init.json", paused: true)
        await setup.confirm()
        #expect(setup.registration == .registered(.pool))
        #expect(setup.reviewNotice == nil && setup.queueSetupError == nil)
        #expect(flow.cli.calls().filter { $0.first != "status" } == [["init", "--builder-pool", "--if-paused-single"]])
    }

    @Test func unexpectedResumeDuringUpgradeIsReportedWithoutChangingDispatch() async throws {
        let flow = try SetupFixture(registered: true); defer { flow.cleanUp() }
        try flow.cli.setPausedDedicated()
        try flow.cli.setPoolStatus(as: "after-init.json", paused: false)
        let setup = flow.model()
        setup.installTerminalCommand = false
        var applied: GUISettings?
        setup.onApplied = { applied = $0 }
        await setup.checkQueue()
        setup.builderChoice = .pool
        await setup.confirm()
        #expect(setup.reviewNotice?.contains("xq status") == true && applied == nil)
        #expect(setup.registration == .registered(.pool) && setup.existingQueueSettings != nil)
        #expect(flow.cli.calls().filter { $0.first != "status" } == [["init", "--builder-pool", "--if-paused-single"]])
    }

    @Test(arguments: ["slotPath", "summaryPath", "reorderedSlots", "restoringOutcome"])
    func inconsistentUpgradeResponseCannotVerifyOrAdoptAPool(_ change: String) async throws {
        let flow = try SetupFixture(registered: true); defer { flow.cleanUp() }
        try flow.cli.setPausedDedicated()
        try flow.cli.setPoolStatus(as: "after-init.json", paused: true) { response in
            var slots = response["builders"] as! [[String: Any]]
            switch change {
            case "slotPath": slots[0]["path"] = "/replacement"
            case "summaryPath":
                response["builder"] = ["mode": "dedicated_pool", "path": "/unexpected", "health": "healthy"]
            case "reorderedSlots": slots.reverse()
            default:
                var jobs = response["jobs"] as! [[String: Any]]
                jobs[0]["phase"] = "restoring" // the idle fixture already has an outcome
                response["jobs"] = jobs
            }
            response["builders"] = slots
        }
        let setup = flow.model()
        setup.installTerminalCommand = false
        var applied = false
        setup.onApplied = { _ in applied = true }
        await setup.checkQueue()
        setup.builderChoice = .pool
        await setup.confirm()
        #expect(setup.hasRun && !applied && setup.queueSetupError != nil)
        #expect(setup.existingQueueSettings == nil && !setup.canConfirm)
        guard case .unavailable = setup.registration else {
            Issue.record("The contradictory pool response must not be accepted as a registration")
            return
        }
    }

    @Test func contradictoryJobAtPreflightCannotAuthorizeAnUpgrade() async throws {
        let flow = try SetupFixture(registered: true); defer { flow.cleanUp() }
        try flow.cli.setPausedDedicated()
        let setup = flow.model()
        await setup.checkQueue()
        setup.builderChoice = .pool
        #expect(setup.canConfirm)
        try flow.cli.setStatus("idle") { response in
            response["paused"] = true
            response["ready_to_edit"] = true
            var jobs = response["jobs"] as! [[String: Any]]
            jobs[0]["phase"] = "restoring"
            response["jobs"] = jobs
        }
        await setup.confirm()
        #expect(!setup.hasRun && !setup.canConfirm && setup.reviewNotice != nil)
        #expect(flow.cli.calls().allSatisfy { $0 == ["status", "--json"] } && flow.homeIsEmpty)
    }

    @Test(arguments: ["active", "restoring", "unverified", "held", "blocked", "unknown", "missingJob"])
    func unsafeUpgradeNeverRunsInitOrInstalls(_ state: String) async throws {
        let flow = try SetupFixture(registered: true); defer { flow.cleanUp() }
        try flow.cli.setStatus(state == "active" || state == "restoring" ? "active" : "idle") { response in
            response["paused"] = true
            response["ready_to_edit"] = state != "unverified" // deliberately inconsistent for the other states
            switch state {
            case "held": response["dispatch_held"] = true
            case "blocked", "unknown":
                response["builder"] = ["mode": "dedicated", "path": "/builder", "health": state]
            case "missingJob": response["active_job_id"] = "job-987"
            case "restoring":
                response["active_job_id"] = nil
                var jobs = response["jobs"] as! [[String: Any]]
                jobs[0]["phase"] = "restoring"
                response["jobs"] = jobs
            default: break
            }
        }
        let setup = flow.model()
        await setup.checkQueue()
        setup.builderChoice = .pool
        #expect(!setup.canConfirm && setup.builderRefusal?.contains("xq doctor") == true)
        #expect(!setup.plannedActions.contains { $0.kind == .queue })
        await setup.confirm()
        #expect(flow.cli.calls() == [["status", "--json"]] && flow.homeIsEmpty)
    }

    @Test func existingModesCannotBeReplacedAndUnknownModesFailClosed() async throws {
        let flow = try SetupFixture(registered: true); defer { flow.cleanUp() }
        let setup = flow.model()
        setup.installTerminalCommand = false
        try flow.cli.setStatus("paused")
        await setup.checkQueue()
        #expect(setup.builderChoice == .mainWorktree && setup.plannedActions.isEmpty)
        #expect(setup.existingQueueSettings == flow.cli.settings)
        setup.builderChoice = .pool
        #expect(setup.builderRefusal?.contains("main worktree") == true)
        await setup.confirm()

        try flow.cli.setPoolStatus()
        await setup.checkQueue()
        #expect(setup.builderChoice == .pool && setup.plannedActions.isEmpty)
        #expect(setup.existingQueueSettings == flow.cli.settings)
        setup.builderChoice = .dedicated
        #expect(!setup.canConfirm && setup.builderRefusal != nil)
        await setup.confirm()

        try flow.cli.setStatus("idle") { $0["builder"] = ["mode": "custom", "path": "/extra", "health": "healthy"] }
        await setup.checkQueue()
        setup.selectedClients = [.codex]
        #expect(!setup.canConfirm && setup.existingQueueSettings == nil)
        #expect(setup.builderRefusal?.contains("compatible xq") == true)
        await setup.confirm()
        #expect(flow.cli.calls().allSatisfy { $0 == ["status", "--json"] })
    }

    @Test func confirmationRevalidatesPauseAndRegistrationBeforeAnyWrites() async throws {
        let flow = try SetupFixture(); defer { flow.cleanUp() }
        let setup = flow.model()
        await setup.checkQueue()
        setup.builderChoice = .pool
        try FileManager.default.removeItem(at: flow.cli.directory.appendingPathComponent("fail-status"))
        try flow.cli.setPausedDedicated()
        await setup.confirm()
        #expect(setup.registration == .registered(.dedicated) && setup.builderChoice == .dedicated)
        #expect(setup.reviewNotice != nil && !setup.hasRun, "fresh pool permission cannot turn into an upgrade")

        setup.builderChoice = .pool
        #expect(setup.canConfirm)
        try flow.cli.setStatus("idle")
        await setup.confirm()
        #expect(setup.builderRefusal?.contains("xq pause") == true && !setup.hasRun)
        #expect(flow.cli.calls().allSatisfy { $0 == ["status", "--json"] } && flow.homeIsEmpty)
    }

    @Test func refusedPoolRetainsDiagnosticAndNeverFallsBackToPlainInit() async throws {
        let flow = try SetupFixture(); defer { flow.cleanUp() }
        let setup = flow.model()
        var applied: GUISettings?
        setup.onApplied = { applied = $0 }
        setup.installTerminalCommand = false
        await setup.checkQueue()
        setup.builderChoice = .pool
        try flow.cli.write("xq init: flag provided but not defined: -builder-pool", as: "fail-init")
        await setup.confirm()
        #expect(setup.queueSetupError?.contains("flag provided but not defined") == true)
        #expect(setup.queueSetupError?.contains("bundled xq") == true)
        #expect(setup.builderChoice == .pool && setup.canConfirm)
        #expect(flow.cli.calls().filter { $0.first != "status" } == [["init", "--builder-pool", "--if-unregistered"]])

        try FileManager.default.removeItem(at: flow.cli.directory.appendingPathComponent("fail-init"))
        try flow.cli.setStatus("idle", as: "after-init.json")
        await setup.confirm()
        #expect(setup.queueSetupError?.contains("did not confirm") == true)
        #expect(setup.registration == .registered(.dedicated) && !setup.canConfirm)
        #expect(applied == nil, "never silently adopt a different registration")
        #expect(setup.existingQueueSettings != nil, "a partial registration can still be opened and paused")

        try flow.cli.setPoolStatus()
        await setup.checkQueue()
        #expect(setup.registration == .registered(.pool) && setup.reviewNotice != nil)
        #expect(setup.queueSetupMessage == nil && setup.queueSetupError == nil && applied == nil)
    }

    @Test func replacingTheFirstBuilderRequiresANewUpgradeDecision() async throws {
        let flow = try SetupFixture(registered: true); defer { flow.cleanUp() }
        try flow.cli.setPausedDedicated()
        let setup = flow.model()
        await setup.checkQueue()
        setup.builderChoice = .pool
        #expect(setup.canConfirm)
        try flow.cli.setStatus("paused") { response in
            response["builder"] = ["mode": "dedicated", "path": "/replacement", "health": "healthy"]
        }
        await setup.confirm()
        #expect(setup.builderChoice == .dedicated && setup.reviewNotice != nil && !setup.hasRun)
        #expect(flow.cli.calls().allSatisfy { $0 == ["status", "--json"] } && flow.homeIsEmpty)
    }

    @Test(arguments: ["--if-unregistered", "--if-paused-single"])
    func olderPoolCLIRejectingTheConditionNeverReceivesAnUnguardedRetry(_ flag: String) async throws {
        let upgrading = flag == "--if-paused-single"
        let flow = try SetupFixture(registered: upgrading); defer { flow.cleanUp() }
        if upgrading { try flow.cli.setPausedDedicated() }
        try flow.cli.write("xq init: flag provided but not defined: \(flag.dropFirst())", as: "fail-init")
        let setup = flow.model()
        setup.selectedClients = [.codex]
        var applied = false
        setup.onApplied = { _ in applied = true }
        await setup.checkQueue()
        setup.builderChoice = .pool
        await setup.confirm()
        #expect(flow.cli.calls().filter { $0.first != "status" } == [["init", "--builder-pool", flag]])
        #expect(setup.queueSetupError?.contains("flag provided but not defined") == true)
        #expect(setup.queueSetupError?.contains("bundled xq") == true)
        #expect(setup.builderChoice == .pool && setup.canConfirm && !applied)
        #expect(setup.outcomes.isEmpty && setup.terminalOutcome == nil && flow.homeIsEmpty)
    }

    @Test func transientReadFailureKeepsTheExplicitChoiceButInvalidatesPermission() async throws {
        let flow = try SetupFixture(); defer { flow.cleanUp() }
        let setup = flow.model()
        setup.installTerminalCommand = false
        await setup.checkQueue()
        setup.builderChoice = .pool
        try flow.cli.write("xq status: unreadable queue", as: "fail-status")
        await setup.confirm()
        #expect(!setup.canConfirm && setup.existingQueueSettings == nil && !setup.hasRun)
        try flow.cli.write("builder is not registered. Run xq init in this repository", as: "fail-status")
        await setup.checkQueue()
        #expect(setup.builderChoice == .pool && setup.canConfirm)
        #expect(flow.cli.calls().allSatisfy { $0 == ["status", "--json"] })
    }
}

/// Hold one completed subprocess result until a later read or a new target
/// has taken over. No timing assumptions about process launch or cancellation.
actor DelayedSetupReply: CommandRunning {
    let delayed: [String]
    private var waiting: CheckedContinuation<Void, Never>?
    private var release: CheckedContinuation<Void, Never>?
    private var held = false
    private var skip: Int

    init(_ arguments: [String], skip: Int = 0) {
        delayed = arguments
        self.skip = skip
    }

    func run(executable: URL, arguments: [String], workingDirectory: URL, timeout: TimeInterval) async throws -> CommandResult {
        let reply = try await ProcessCommandRunner().run(
            executable: executable, arguments: arguments, workingDirectory: workingDirectory, timeout: timeout)
        if arguments == delayed && !held {
            if skip > 0 { skip -= 1; return reply }
            held = true
            await withCheckedContinuation { release = $0; waiting?.resume(); waiting = nil }
        }
        return reply
    }

    func waitForReply() async {
        if held { return }
        await withCheckedContinuation { waiting = $0 }
    }

    func deliver() { release?.resume(); release = nil }
}

extension BuilderSetupTests {
    @Test(arguments: ["cli", "repo", "roundTrip", "refresh"])
    func newestReadOwnsRegistrationAndActivity(_ change: String) async throws {
        let flow = try SetupFixture(registered: true); defer { flow.cleanUp() }
        let other = try SetupFixture(registered: true); defer { other.cleanUp() }
        let gate = DelayedSetupReply(["status", "--json"])
        let setup = flow.model(runner: { gate })
        let first = Task { await setup.checkQueue() }
        await gate.waitForReply()
        #expect(setup.registration == .checking && setup.isBusy && setup.existingQueueSettings == nil)
        switch change {
        case "cli": setup.useCustomCLI(other.cli.executable.path)
        case "repo": setup.repositoryPath = other.cli.repository.path
        case "roundTrip":
            setup.repositoryPath = other.cli.repository.path
            setup.repositoryPath = flow.cli.repository.path
        default: break
        }
        try flow.cli.setPoolStatus()
        try other.cli.setPoolStatus()
        await setup.checkQueue()
        #expect(setup.registration == .registered(.pool) && !setup.isBusy)
        await gate.deliver()
        await first.value
        #expect(setup.registration == .registered(.pool) && setup.builderChoice == .pool)
        #expect(!setup.isBusy && setup.existingQueueSettings == setup.settings)
    }

    @Test(arguments: [["init"], ["install", "claude", "--global"], ["install", "codex", "--global"]])
    func changingTargetDuringConfirmationDiscardsOldResultsAndStopsFollowingSteps(_ delayed: [String]) async throws {
        let flow = try SetupFixture(); defer { flow.cleanUp() }
        let other = try SetupFixture(registered: true); defer { other.cleanUp() }
        let gate = DelayedSetupReply(delayed)
        let setup = flow.model(runner: { gate })
        var applied: [GUISettings] = []
        setup.onApplied = { applied.append($0) }
        setup.goForward()
        setup.selectedClients = [.claude, .codex]
        // Exercise both an intermediate response and the last await in the plan.
        let lastInstall = delayed == ["install", "codex", "--global"]
        setup.installTerminalCommand = !lastInstall
        try flow.cli.setStatus("idle", as: "after-init.json")
        await setup.checkQueue()
        let submitted = Task { await setup.confirm() }
        await gate.waitForReply()
        #expect(setup.isConfirming && !setup.canConfirm)
        setup.goBack()
        setup.handleScroll(.init(fingerDeltaX: 120, phase: .began))
        #expect(setup.page == .review)
        setup.useCustomCLI(other.cli.executable.path)
        setup.repositoryPath = other.cli.repository.path
        await setup.checkQueue()
        await gate.deliver()
        await submitted.value
        #expect(other.cli.calls() == [["status", "--json"]])
        #expect(flow.cli.calls().contains(["install", "codex", "--global"]) == lastInstall)
        #expect(setup.queueSetupMessage == nil && setup.queueSetupError == nil && setup.outcomes.isEmpty)
        #expect(applied.isEmpty && !setup.hasRun && !setup.isBusy && flow.homeIsEmpty)
        #expect(setup.registration == .registered(.dedicated))
    }
}
