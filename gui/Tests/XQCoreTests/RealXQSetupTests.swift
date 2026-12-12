import Foundation
import Testing
@testable import XQCore

/// Drives the real `xq` binary from the setup model, inside a temporary home
/// and temporary Git worktrees. Set `XQ_BIN` to a built binary
/// (`go build -o /tmp/xq ./cmd/xq`); without it these tests are skipped.
private let realXQ: String? = ProcessInfo.processInfo.environment["XQ_BIN"]
private let oldXQ: String? = ProcessInfo.processInfo.environment["XQ_OLD_BIN"]

private struct RealRepo {
    let root: URL
    var home: URL { root.appendingPathComponent("home", isDirectory: true) }
    var main: URL { root.appendingPathComponent("main repo", isDirectory: true) }
    var linked: URL { root.appendingPathComponent("task worktree", isDirectory: true) }
    var wrapper: URL { root.appendingPathComponent("xq wrapper.sh") }

    init(xq: String) throws {
        let fm = FileManager.default
        root = fm.temporaryDirectory.appendingPathComponent("xq real \(UUID().uuidString)", isDirectory: true)
        try fm.createDirectory(at: home, withIntermediateDirectories: true)
        try fm.createDirectory(at: main, withIntermediateDirectories: true)
        // The GUI launches the executable directly, so HOME is set by a wrapper
        // that keeps every registration, state and builder path inside the sandbox.
        try "#!/bin/sh\nHOME='\(home.path)' CODEX_HOME= CLAUDE_CONFIG_DIR= XDG_CONFIG_HOME= OPENCODE_CONFIG_DIR= XDG_STATE_HOME= XDG_DATA_HOME= GIT_CONFIG_NOSYSTEM=1 exec '\(xq)' \"$@\"\n"
            .write(to: wrapper, atomically: true, encoding: .utf8)
        try fm.setAttributes([.posixPermissions: 0o755], ofItemAtPath: wrapper.path)
        try git(main, "init", "-q", "-b", "main")
        try git(main, "-c", "user.email=t@example.com", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "init")
        try git(main, "worktree", "add", "-q", "-b", "task", linked.path)
    }

    func cleanUp() { try? FileManager.default.removeItem(at: root) }

    func git(_ dir: URL, _ args: String...) throws {
        let p = Process()
        p.executableURL = URL(fileURLWithPath: "/usr/bin/git")
        p.arguments = args
        p.environment = ["HOME": home.path, "GIT_CONFIG_NOSYSTEM": "1", "PATH": "/usr/bin:/bin"]
        p.currentDirectoryURL = dir
        p.standardOutput = FileHandle.nullDevice
        p.standardError = FileHandle.nullDevice
        try p.run(); p.waitUntilExit()
        guard p.terminationStatus == 0 else { throw XQError.launchFailed("git \(args) failed") }
    }

    func exists(_ relative: String, in worktree: URL) -> Bool {
        FileManager.default.fileExists(atPath: worktree.appendingPathComponent(relative).path)
    }
}

@MainActor
@Suite(.enabled(if: realXQ != nil, "set XQ_BIN to a built xq binary")) struct RealXQSetupTests {
    private func model(_ repo: RealRepo, worktree: URL,
                       runner: @escaping @Sendable () -> any CommandRunning = { ProcessCommandRunner() }) -> SetupViewModel {
        SetupViewModel(
            settings: GUISettings(cliPath: repo.wrapper.path, repositoryPath: worktree.path),
            locator: ExecutableLocator(environment: [:], home: repo.home.path) { _ in false }, runner: runner)
    }

    @Test func accountInstallWorksAcrossWorktreesWithoutTerminalOrPerProjectFiles() async throws {
        let repo = try RealRepo(xq: realXQ!); defer { repo.cleanUp() }
        let locator = ExecutableLocator(environment: [:], home: repo.home.path) { $0 == "/usr/bin/codex" }
        func launch(_ source: URL) -> SetupViewModel {
            SetupViewModel(
                settings: GUISettings(cliPath: repo.wrapper.path, repositoryPath: source.path),
                locator: locator, bundled: nil)
        }
        let setup = launch(repo.linked)
        setup.installTerminalCommand = false
        await setup.inspectAgents()
        await setup.checkQueue()
        #expect(setup.agentScope == .account)
        #expect(setup.accountFiles(for: .codex)?.state == .missing)
        #expect(setup.selectedClients == [.codex])
        setup.selectClient(.claude, selected: true)
        setup.goForward()
        #expect(setup.reviewActions.count == 2, "one builder action and one grouped integration action")
        #expect(setup.reviewActions.last?.files.contains("~/.codex/hooks.json") == true)
        #expect(setup.reviewActions.last?.files.contains("~/.claude/settings.json") == true)
        #expect(try FileManager.default.contentsOfDirectory(atPath: repo.home.path).isEmpty)
        await setup.confirm(reviewedAgents: setup.agentSelection)
        #expect(setup.finishedOutcomes.count == 2 && setup.finishedOutcomes.allSatisfy(\.isSuccess))
        #expect(setup.outcomes[.codex]?.arguments == ["install", "codex", "--global"])
        #expect(setup.outcomes[.codex]?.repositoryInstructions == nil)
        #expect(setup.outcomes[.codex]?.trustSteps.first?.contains("/hooks") == true)
        for path in [".agents/skills/xcodequeue/SKILL.md", ".codex/hooks.json", ".claude/settings.json"] {
            #expect(repo.exists(path, in: repo.home))
            #expect(!repo.exists(path, in: repo.main) && !repo.exists(path, in: repo.linked))
        }
        #expect(!repo.exists(".config/opencode", in: repo.home))
        #expect(!repo.exists(".local/bin/xq", in: repo.home) && !repo.exists(".zshenv", in: repo.home))
        let helper = "\"$HOME/.local/share/xcodequeue/agents/xq\""
        #expect(try shell(repo, in: repo.main, "\(helper) route") == "queue")
        #expect(try shell(repo, in: repo.linked, "\(helper) route") == "queue")
        #expect(try shell(repo, in: repo.home, "\(helper) route") == "direct")

        setup.goBack()
        #expect(setup.installedForAccount(.codex))
        setup.agentScope = .worktree
        #expect(setup.selectedClients.isEmpty && setup.plannedActions.isEmpty)
        setup.selectClient(.codex, selected: true)
        #expect(setup.plannedNotes.contains { $0.contains("twice") })
        setup.agentScope = .account
        #expect(setup.selectedClients.isEmpty && setup.plannedActions.isEmpty && !setup.canConfirm)
        setup.selectClient(.codex, selected: true)
        #expect(setup.selectedClients.isEmpty)

        let reopened = launch(repo.main)
        await reopened.inspectAgents()
        await reopened.checkQueue()
        #expect(reopened.accountFiles(for: .codex)?.state == .installed)
        #expect(reopened.selectedClients.isEmpty && reopened.plannedActions.isEmpty)
        reopened.agentScope = .worktree
        reopened.selectClient(.codex, selected: true)
        #expect(reopened.plannedNotes.contains { $0.contains("twice") })
    }

    @Test func refusesUnsupportedGlobalInstallWithoutFallingBackToWorktree() async throws {
        let repo = try RealRepo(xq: oldXQ ?? realXQ!); defer { repo.cleanUp() }
        guard oldXQ != nil else { return }
        let setup = model(repo, worktree: repo.linked)
        setup.selectedClients = [.codex]
        await setup.installSelected()
        #expect(setup.outcomes[.codex]?.isSuccess == false)
        #expect(!repo.exists(".codex", in: repo.home) && !repo.exists(".codex", in: repo.linked))
        #expect(!repo.exists(".agents", in: repo.home) && !repo.exists(".agents", in: repo.linked))
    }

    @Test func accountReviewMovesOnlyExplicitChoicesAndRemovesAnExistingDuplicate() async throws {
        let repo = try RealRepo(xq: realXQ!); defer { repo.cleanUp() }
        let source = model(repo, worktree: repo.linked)
        source.agentScope = .worktree
        source.selectedClients = Set(AgentClient.allCases)
        await source.installSelected()
        #expect(source.finishedOutcomes.allSatisfy { $0.isSuccess })
        let account = model(repo, worktree: repo.main)
        await account.install(.opencode)
        #expect(account.outcomes[.opencode]?.isSuccess == true)
        #expect(await AgentClient.worktreeClients(at: repo.main.path).isEmpty)
        #expect(await AgentClient.worktreeClients(at: repo.linked.path) == AgentClient.allCases)
        let setup = model(repo, worktree: repo.linked)
        setup.prepareIntegrationReview()
        await setup.inspectAgents()
        await setup.checkQueue()
        #expect(setup.installedForAccount(.opencode))
        #expect(setup.integrationHint(for: .opencode) == "Remove project copy")
        #expect(!setup.needsWorktreeInspection)
        #expect(setup.integrationHint(for: .codex) == "Move to account")
        #expect(setup.agentSelection.clients.isEmpty && !setup.installTerminalCommand)
        setup.selectMigration(.opencode, selected: true)
        setup.selectMigration(.codex, selected: true)
        setup.goForward()
        let actions = setup.reviewActions
        #expect(actions.count == 3)
        #expect(actions.contains { $0.details.contains("Back up and remove .opencode/plugins/xcodequeue.js") })
        #expect(actions.contains { $0.details.contains("Back up and remove only the XcodeQueue hook in .codex/hooks.json") })
        #expect(!setup.plannedNotes.contains { $0.contains("twice") })
        #expect(setup.plannedNotes.filter { $0.contains("backups/") }.count == 1)
        #expect(repo.exists(".opencode/plugins/xcodequeue.js", in: repo.linked))
        #expect(!repo.exists(".codex/hooks.json", in: repo.home))
        let reviewed = setup.agentSelection
        setup.selectMigration(.codex, selected: false)
        await setup.confirm(reviewedAgents: reviewed)
        #expect(!setup.hasRun && setup.reviewNotice != nil)
        #expect(repo.exists(".opencode/plugins/xcodequeue.js", in: repo.linked))
        #expect(!repo.exists(".local/state/xcodequeue", in: repo.home))
        setup.selectMigration(.codex, selected: true)
        await setup.confirm(reviewedAgents: setup.agentSelection)
        #expect(setup.finishedOutcomes.map(\.client) == [.codex, .opencode])
        for outcome in setup.finishedOutcomes {
            #expect(outcome.isSuccess && outcome.isMigration && !outcome.changedNothing, "\(outcome.stderr)")
            #expect(outcome.backupPath?.hasPrefix("~/.local/share/xcodequeue/agents/backups/") == true)
        }
        #expect(repo.exists(".codex/hooks.json", in: repo.home))
        #expect(repo.exists(".config/opencode/plugins/xcodequeue.js", in: repo.home))
        #expect(!repo.exists(".opencode/plugins/xcodequeue.js", in: repo.linked))
        #expect(!repo.exists(".codex/hooks/xcodequeue-pre-command.py", in: repo.linked))
        #expect(repo.exists(".claude/hooks/xcodequeue-pre-command.sh", in: repo.linked))
        #expect(!repo.exists(".claude", in: repo.home))
        #expect(!repo.exists(".local/bin/xq", in: repo.home))
        #expect(setup.plannedActions.isEmpty)
        #expect(await AgentClient.worktreeClients(at: repo.linked.path) == [.claude])
    }

    @Test func staleWorktreePreviewCannotTurnIntoAPlainAccountInstall() async throws {
        let repo = try RealRepo(xq: realXQ!); defer { repo.cleanUp() }
        let setup = model(repo, worktree: repo.linked)
        setup.agentScope = .worktree
        await setup.install(.opencode)
        setup.agentScope = .account
        setup.prepareIntegrationReview()
        await setup.inspectAgents()
        await setup.checkQueue()
        #expect(setup.migration(for: .opencode) != nil)
        setup.selectMigration(.opencode, selected: true)
        let plugin = repo.linked.appendingPathComponent(".opencode/plugins/xcodequeue.js")
        try "edited plugin".write(to: plugin, atomically: true, encoding: .utf8)
        setup.goForward()
        await setup.confirm(reviewedAgents: setup.agentSelection)
        let result = try #require(setup.outcomes[.opencode])
        #expect(!result.isSuccess && result.isMigration && result.stderr.contains("changed"))
        #expect(!repo.exists(".config/opencode", in: repo.home))
        #expect(try String(contentsOf: plugin, encoding: .utf8) == "edited plugin")
        setup.goBack()
        await setup.inspectAgents()
        #expect(setup.migration(for: .opencode) == nil)
        #expect(setup.accountFiles(for: .opencode)?.worktree?.detail?.contains("custom content") == true)
        #expect(!setup.isMoving(.opencode) && setup.selectedClients.isEmpty)
    }

    @Test func changingProjectOrScopeAlwaysDropsApprovalToMove() async throws {
        let repo = try RealRepo(xq: realXQ!); defer { repo.cleanUp() }
        let setup = model(repo, worktree: repo.linked)
        setup.agentScope = .worktree
        await setup.install(.opencode)
        setup.agentScope = .account
        await setup.inspectAgents()
        setup.selectMigration(.opencode, selected: true)
        #expect(setup.isMoving(.opencode))
        setup.agentScope = .worktree
        #expect(setup.agentSelection.clients.isEmpty && !setup.isMoving(.opencode))
        setup.agentScope = .account
        setup.selectMigration(.opencode, selected: true)
        #expect(setup.isMoving(.opencode))
        setup.repositoryPath = repo.main.path
        #expect(setup.migration(for: .opencode) == nil && setup.agentSelection.clients.isEmpty)
        await setup.inspectAgents()
        #expect(setup.migration(for: .opencode) == nil)
        #expect(repo.exists(".opencode/plugins/xcodequeue.js", in: repo.linked))
    }

    @Test func installsIdempotentlyIntoTheSelectedLinkedWorktreeOnly() async throws {
        let repo = try RealRepo(xq: realXQ!); defer { repo.cleanUp() }
        let setup = model(repo, worktree: repo.linked)
        #expect(setup.scope?.kind == .linkedWorktree)
        setup.agentScope = .worktree
        setup.selectedClients = [.claude, .codex, .opencode]
        await setup.installSelected()

        #expect(setup.finishedOutcomes.map(\.client) == [.claude, .codex, .opencode])
        #expect(setup.finishedOutcomes.allSatisfy { $0.isSuccess }, "\(setup.finishedOutcomes.map(\.stderr))")
        #expect(setup.outcomes[.claude]?.changed.contains(".claude/settings.json") == true)
        #expect(setup.outcomes[.codex]?.trustSteps.first?.hasPrefix("codex: ") == true)
        #expect(repo.exists(".claude/skills/xcodequeue/SKILL.md", in: repo.linked))
        #expect(repo.exists(".opencode/plugins/xcodequeue.js", in: repo.linked))
        #expect(!repo.exists(".claude", in: repo.main), "the other worktree is untouched")
        #expect(!repo.exists(".claude", in: repo.home), "no global configuration is written")

        await setup.installSelected()
        #expect(setup.finishedOutcomes.allSatisfy { $0.isSuccess && $0.changed.isEmpty }, "rerun changes nothing")
        #expect(setup.outcomes[.claude]?.unchanged.isEmpty == false)
    }

    @Test func conflictPreservesCustomFileAndKeepsPartialReport() async throws {
        let repo = try RealRepo(xq: realXQ!); defer { repo.cleanUp() }
        let skill = repo.main.appendingPathComponent(".claude/skills/xcodequeue/SKILL.md")
        try FileManager.default.createDirectory(at: skill.deletingLastPathComponent(), withIntermediateDirectories: true)
        try "my own skill\n".write(to: skill, atomically: true, encoding: .utf8)
        let setup = model(repo, worktree: repo.main)
        setup.agentScope = .worktree
        setup.selectedClients = [.claude, .opencode]
        await setup.installSelected()

        let claude = try #require(setup.outcomes[.claude])
        #expect(claude.state == .conflict && claude.exitCode == 1)
        #expect(claude.conflicts.contains { $0.path == ".claude/skills/xcodequeue/SKILL.md" && !$0.resolution.isEmpty })
        #expect(claude.trustDeferred)
        #expect(!claude.unchanged.isEmpty || !claude.changed.isEmpty, "partial stdout is kept")
        let kept = try String(contentsOf: skill, encoding: .utf8)
        #expect(kept == "my own skill\n", "custom content preserved")
        #expect(setup.outcomes[.opencode]?.isSuccess == true, "an independent client still installs")
    }

    @Test func queueSetupRegistersOnlyWhenAsked() async throws {
        let repo = try RealRepo(xq: realXQ!); defer { repo.cleanUp() }
        let setup = model(repo, worktree: repo.main)
        await setup.checkQueue()
        #expect(setup.registration == .unregistered)
        let state = repo.home.appendingPathComponent(".local")
        #expect(!FileManager.default.fileExists(atPath: state.path), "checking creates nothing")
        setup.installTerminalCommand = false
        await setup.confirm()
        #expect(setup.queueSetupError == nil, "\(setup.queueSetupError ?? "")")
        #expect(setup.registration == .registered(.dedicated))
        #expect(!repo.exists(".claude", in: repo.main), "queue setup is separate from agent installation")
    }

    @Test func setupThroughASymlinkRegistersAndInstallsOnlyInTheReviewedRepository() async throws {
        let source = try RealRepo(xq: realXQ!); defer { source.cleanUp() }
        let destination = try RealRepo(xq: realXQ!); defer { destination.cleanUp() }
        let link = source.main.appendingPathComponent("link")
        let folder = destination.linked.appendingPathComponent("Sources")
        try FileManager.default.createDirectory(at: folder, withIntermediateDirectories: false)
        try FileManager.default.createSymbolicLink(at: link, withDestinationURL: folder)
        let setup = model(source, worktree: link)
        setup.installTerminalCommand = false
        setup.agentScope = .worktree
        setup.selectedClients = [.codex]
        var applied: GUISettings?
        setup.onApplied = { applied = $0 }
        await setup.checkQueue()
        let root = destination.linked.resolvingSymlinksInPath().path
        #expect(setup.scope?.root == root && setup.scope?.kind == .linkedWorktree)
        #expect(setup.plannedActions.last?.details.first?.contains(root) == true)
        await setup.confirm()
        #expect(applied?.repositoryPath == root && setup.registration == .registered(.dedicated))
        #expect(destination.exists(".codex/hooks.json", in: destination.linked))
        #expect(!destination.exists(".codex", in: destination.main) && !source.exists(".codex", in: source.main))

        // Read both repositories with the same CLI wrapper and disposable HOME.
        let original = model(source, worktree: source.main)
        let reviewed = model(source, worktree: destination.main)
        await original.checkQueue()
        await reviewed.checkQueue()
        #expect(original.registration == .unregistered && reviewed.registration == .registered(.dedicated))
    }

    @Test func newPoolGivesBothWorktreesTheSameQueueAndLeavesTheirEditsAlone() async throws {
        let repo = try RealRepo(xq: realXQ!); defer { repo.cleanUp() }
        let setup = model(repo, worktree: repo.linked)
        for worktree in [repo.main, repo.linked] {
            try "local draft".write(to: worktree.appendingPathComponent("draft.txt"), atomically: true, encoding: .utf8)
        }
        setup.installTerminalCommand = false
        await setup.checkQueue()
        #expect(setup.registration == .unregistered && setup.builderChoice == .dedicated)
        setup.builderChoice = .pool
        setup.goForward(); setup.goBack(); setup.goForward()
        #expect(!repo.exists(".local", in: repo.home))
        await setup.confirm()
        #expect(setup.queueSetupError == nil, "\(setup.queueSetupError ?? "")")
        #expect(setup.registration == .registered(.pool) && setup.plannedActions.isEmpty)
        let status = try await setup.settings.makeClient().queueStatus()
        let slots = try #require(status.builders)
        #expect(status.schemaVersion == 2 && !status.paused && !status.readyToEdit)
        #expect(slots.map(\.id) == ["slot-1", "slot-2"] && Set(slots.map(\.path)).count == 2)
        for slot in slots {
            #expect(slot.checkoutVerified && slot.health == .healthy && slot.outputDir != nil)
            let builder = URL(fileURLWithPath: slot.path, isDirectory: true)
            var relationship: FileManager.URLRelationship = .other
            try FileManager.default.getRelationship(&relationship, ofDirectoryAt: repo.home, toItemAt: builder)
            #expect(relationship == .contains, "builder \(slot.path) outside disposable home \(repo.home.path)")
            #expect(repo.exists(".git", in: builder))
        }
        for worktree in [repo.main, repo.linked] {
            let reopened = model(repo, worktree: worktree)
            reopened.installTerminalCommand = false
            await reopened.checkQueue()
            #expect(reopened.builderChoice == .pool && !reopened.canConfirm)
            #expect(try await reopened.settings.makeClient().queueStatus().builders == slots)
            #expect(try String(contentsOf: worktree.appendingPathComponent("draft.txt"), encoding: .utf8) == "local draft")
        }
    }

    @Test func explicitUpgradePreservesFirstBuilderHistoryPendingJobsAndPause() async throws {
        let repo = try RealRepo(xq: realXQ!); defer { repo.cleanUp() }
        let setup = model(repo, worktree: repo.main)
        setup.installTerminalCommand = false
        await setup.checkQueue()
        await setup.confirm()
        let client = try setup.settings.makeClient()
        let before = try await client.queueStatus()
        #expect(before.builder.mode == .dedicated && !before.paused)
        setup.builderChoice = .pool
        await setup.confirm()
        #expect(try await client.queueStatus() == before, "the GUI must not promote even an empty unpaused queue")

        try await client.pause()
        for _ in 0..<2 {
            let run = try await ProcessCommandRunner().run(
                executable: repo.wrapper, arguments: ["run", "--", "/usr/bin/true"],
                workingDirectory: repo.linked, timeout: 20)
            try #require(run.exitCode == 0, "\(run.stderrString)")
        }
        try await client.cancel("job-1")
        await setup.checkQueue()
        #expect(setup.canConfirm && setup.builderChoice == .pool)
        await setup.confirm()
        #expect(setup.queueSetupError == nil, "\(setup.queueSetupError ?? "")")
        #expect(setup.reviewNotice == nil, "\(setup.reviewNotice ?? "")")
        let pool = try await client.queueStatus()
        #expect(pool.builder.mode == .pool && pool.paused && pool.readyToEdit)
        #expect(pool.builders?.first?.path == before.builder.path)
        #expect(pool.jobs.map(\.id) == ["job-1", "job-2"])
        #expect(pool.jobs.map(\.state) == [.outcome(.cancelled), .phase(.queued)])
    }

    /// Delay delivery of the final read after the subprocess has exited. This
    /// puts the competing CLI action in the exact gap only guarded init closes.
    @Test(arguments: [false, true])
    func competingInitOrResumeAfterPreflightCannotPromoteTheQueue(_ upgrading: Bool) async throws {
        let repo = try RealRepo(xq: realXQ!); defer { repo.cleanUp() }
        let gate = DelayedSetupReply(["status", "--json"], skip: 1)
        let setup = model(repo, worktree: repo.linked, runner: { gate })
        let competitor = try model(repo, worktree: repo.main).settings.makeClient()
        if upgrading {
            _ = try await competitor.initialize()
            try await competitor.pause()
        }
        setup.installTerminalCommand = false
        setup.selectedClients = [.codex]
        var applied = false
        setup.onApplied = { _ in applied = true }
        await setup.checkQueue()
        setup.builderChoice = .pool
        try #require(setup.canConfirm && setup.plannedActions.first?.kind == .queue)
        let submitted = Task { await setup.confirm() }
        await gate.waitForReply()
        do {
            if upgrading { try await competitor.resume() }
            else { _ = try await competitor.initialize() }
        } catch {
            await gate.deliver()
            await submitted.value
            throw error
        }
        await gate.deliver()
        await submitted.value
        let flag = upgrading ? "--if-paused-single" : "--if-unregistered"
        #expect(setup.queueSetupError?.contains(flag) == true && setup.queueSetupError?.contains("xq status") == true)
        #expect(!applied && setup.registration == .registered(.dedicated))
        #expect(!repo.exists(".codex", in: repo.linked))
        let current = try await competitor.queueStatus()
        #expect(current.builder.mode == .dedicated && !current.paused && current.builders == nil)
    }

    @Test(.enabled(if: oldXQ != nil, "set XQ_OLD_BIN to an xq without conditional pool setup"), arguments: [false, true])
    func oldCLIRefusesPoolSetupWithoutFallback(_ upgrading: Bool) async throws {
        let repo = try RealRepo(xq: oldXQ!); defer { repo.cleanUp() }
        let setup = model(repo, worktree: repo.main)
        let client = try setup.settings.makeClient()
        if upgrading {
            _ = try await client.initialize()
            try await client.pause()
        }
        setup.installTerminalCommand = false
        await setup.checkQueue()
        setup.builderChoice = .pool
        try #require(setup.canConfirm)
        await setup.confirm()
        #expect(setup.queueSetupError?.contains("bundled xq") == true)
        #expect(setup.registration == (upgrading ? .registered(.dedicated) : .unregistered))
        if upgrading {
            let current = try await client.queueStatus()
            #expect(current.paused && current.builder.mode == .dedicated)
        }
    }

    // MARK: Streamlined setup with the real binary

    private func shell(_ repo: RealRepo, in directory: URL, _ script: String) throws -> String {
        let process = Process()
        process.executableURL = URL(fileURLWithPath: "/bin/zsh")
        process.arguments = ["-l", "-c", script]
        process.environment = ["HOME": repo.home.path, "PATH": "/usr/bin:/bin:/usr/sbin:/sbin", "TERM": "dumb"]
        process.currentDirectoryURL = directory
        let out = Pipe()
        process.standardOutput = out
        process.standardError = FileHandle.nullDevice
        try process.run()
        let data = out.fileHandleForReading.readDataToEndOfFile()
        process.waitUntilExit()
        return String(decoding: data, as: UTF8.self).trimmingCharacters(in: .whitespacesAndNewlines)
    }

    @Test func oneConfirmationSetsUpTheSelectedWorktreeAndTheTerminalCommand() async throws {
        let repo = try RealRepo(xq: realXQ!); defer { repo.cleanUp() }
        let terminal = TerminalCommandInstaller(
            home: repo.home, source: URL(fileURLWithPath: realXQ!), shell: .zsh, environment: [:],
            extraSearchDirectories: [])
        let setup = SetupViewModel(
            settings: GUISettings(cliPath: repo.wrapper.path, repositoryPath: repo.linked.path, cliSource: .bundled),
            locator: ExecutableLocator(environment: [:], home: repo.home.path) { _ in false },
            terminal: terminal, bundled: repo.wrapper)
        setup.agentScope = .worktree
        setup.selectedClients = [.claude, .opencode]
        #expect(try shell(repo, in: repo.linked, "command -v xq").isEmpty, "no xq on PATH before setup")

        await setup.checkQueue()
        #expect(setup.registration == .unregistered)
        #expect(!FileManager.default.fileExists(atPath: repo.home.appendingPathComponent(".local").path), "planning writes nothing")
        await setup.confirm()

        #expect(setup.queueSetupError == nil, "\(setup.queueSetupError ?? "")")
        #expect(setup.registration == .registered(.dedicated), "the queue was refreshed after setup")
        #expect(setup.outcomes[.claude]?.isSuccess == true && setup.outcomes[.opencode]?.isSuccess == true)
        #expect(repo.exists(".claude/skills/xcodequeue/SKILL.md", in: repo.linked))
        #expect(repo.exists(".opencode/plugins/xcodequeue.js", in: repo.linked))
        #expect(!repo.exists(".codex", in: repo.linked), "unselected client untouched")
        #expect(!repo.exists(".claude", in: repo.main), "other worktree untouched")
        #expect(setup.terminalOutcome?.isSuccess == true, "\(String(describing: setup.terminalOutcome))")

        // A new login shell with no xq on PATH finds the installed copy, and it works on its own.
        let found = try shell(repo, in: repo.linked, "command -v xq")
        #expect(URL(fileURLWithPath: found).resolvingSymlinksInPath().path
                == repo.home.appendingPathComponent(".local/bin/xq").resolvingSymlinksInPath().path, "\(found)")
        let fromShell = try shell(repo, in: repo.linked, "xq status --json")
        #expect(fromShell.contains("\"schema_version\""), "\(fromShell)")
        let fromGUI = try await setup.settings.makeClient().queueStatus()
        #expect(fromShell.contains(fromGUI.builder.path), "terminal and GUI see the same queue")

        // Repeating changes nothing; deleting the command leaves the GUI working until an explicit restore.
        let zshenv = try String(contentsOf: repo.home.appendingPathComponent(".zshenv"), encoding: .utf8)
        await setup.confirm()
        #expect(try String(contentsOf: repo.home.appendingPathComponent(".zshenv"), encoding: .utf8) == zshenv)
        try FileManager.default.removeItem(at: repo.home.appendingPathComponent(".local/bin/xq"))
        #expect(try shell(repo, in: repo.linked, "command -v xq").isEmpty)
        #expect(try await setup.settings.makeClient().queueStatus().builder.mode == .dedicated)
        let model = TerminalCommandModel(installer: terminal)
        #expect(model.needsRestore)
        await model.install()
        #expect(try shell(repo, in: repo.linked, "xq status --json").contains("\"schema_version\""))
        #expect(try String(contentsOf: repo.home.appendingPathComponent(".zshenv"), encoding: .utf8) == zshenv)
    }
}
