import Foundation
import Testing
@testable import XQCore

/// The streamlined flow: choose, review, one confirmation. A fake `xq` records the
/// calls and a disposable HOME holds the Terminal command.
struct SetupFixture {
    let cli: FakeCLI
    let home: URL
    let packaged: URL
    let terminal: TerminalCommandInstaller

    init(shell: ShellKind = .zsh, registered: Bool = false) throws {
        cli = try FakeCLI()
        try FileManager.default.createDirectory(
            at: cli.repository.appendingPathComponent(".git"), withIntermediateDirectories: true)
        home = cli.directory.appendingPathComponent("home", isDirectory: true)
        try FileManager.default.createDirectory(at: home, withIntermediateDirectories: true)
        packaged = cli.directory.appendingPathComponent("Fake.app/Contents/Helpers/xq")
        try FileManager.default.createDirectory(at: packaged.deletingLastPathComponent(), withIntermediateDirectories: true)
        try "#!/bin/sh\necho packaged\n".write(to: packaged, atomically: true, encoding: .utf8)
        try FileManager.default.setAttributes([.posixPermissions: 0o755], ofItemAtPath: packaged.path)
        terminal = TerminalCommandInstaller(
            home: home, source: packaged, shell: shell, environment: [:], extraSearchDirectories: [])
        if registered { try cli.setStatus("idle") }
        else { try cli.write("builder is not registered. Run xq init in this repository\n", as: "fail-status") }
    }

    var command: URL { home.appendingPathComponent(".local/bin/xq") }
    var homeIsEmpty: Bool { ((try? FileManager.default.contentsOfDirectory(atPath: home.path)) ?? []).isEmpty }
    func cleanUp() { cli.cleanUp() }

    @MainActor func model(runner: @escaping @Sendable () -> any CommandRunning = { ProcessCommandRunner() }) -> SetupViewModel {
        SetupViewModel(
            settings: cli.settings, locator: ExecutableLocator(environment: [:], home: home.path) { _ in false },
            runner: runner, terminal: terminal, bundled: packaged)
    }
}

@MainActor
@Suite struct SetupFlowTests {
    @Test func openingPagingAndSkippingWriteNothing() async throws {
        let flow = try SetupFixture(); defer { flow.cleanUp() }
        let setup = flow.model()
        setup.goForward(); setup.goBack(); setup.go(to: .review)
        setup.handleScroll(.init(fingerDeltaX: -120, phase: .began))
        setup.refreshTerminalStatus(); setup.redetectClients()
        await Task.yield()
        #expect(flow.cli.calls().isEmpty)
        #expect(flow.homeIsEmpty, "no Terminal command, PATH edit or record from navigation")
        #expect(!setup.canConfirm, "the queue has not even been read yet")
        await setup.confirm()
        #expect(flow.cli.calls().isEmpty && flow.homeIsEmpty && !setup.hasRun)
    }

    @Test func oneConfirmationRunsQueueAgentsAndTerminalThenRefreshes() async throws {
        let flow = try SetupFixture(); defer { flow.cleanUp() }
        let setup = flow.model()
        setup.selectedClients = [.claude, .codex]
        var applied: [GUISettings] = []
        setup.onApplied = { applied.append($0) }

        await setup.checkQueue()
        #expect(setup.registration == .unregistered)
        #expect(setup.plannedActions.map(\.kind) == [.queue, .agent(.claude), .agent(.codex), .terminal])
        #expect(setup.plannedActions.last?.details == ["Copy xq to ~/.local/bin/xq", "Put ~/.local/bin first on PATH in ~/.zshenv and ~/.zprofile for new Terminal windows"])
        #expect(flow.cli.calls() == [["status", "--json"]], "planning only reads")
        #expect(flow.homeIsEmpty)

        try flow.cli.setStatus("idle", as: "after-init.json")
        await setup.confirm()

        #expect(flow.cli.calls() == [
            ["status", "--json"], ["status", "--json"], ["init"], ["install", "claude", "--global"], ["install", "codex", "--global"], ["status", "--json"],
        ], "dedicated builder by default, one install per client, queue read again")
        #expect(setup.hasRun && setup.registration == .registered(.dedicated))
        #expect(setup.outcomes[.claude]?.isSuccess == true && setup.outcomes[.codex]?.isSuccess == true)
        #expect(setup.terminalOutcome?.isSuccess == true && setup.terminalStatus.isCurrent)
        #expect(FileManager.default.isExecutableFile(atPath: flow.command.path))
        #expect(applied.count == 1 && applied[0].cliSource == .custom, "settings handed back once")
        #expect(setup.plannedActions.isEmpty, "everything chosen is done")
        await setup.confirm()
        #expect(flow.cli.calls().count == 6, "nothing left to do, so confirming again runs nothing")
    }

    @Test func settingsHandedBackUseTheBundledCopyByDefault() async throws {
        let flow = try SetupFixture(registered: true); defer { flow.cleanUp() }
        let setup = SetupViewModel(
            settings: GUISettings(repositoryPath: flow.cli.repository.path),
            locator: ExecutableLocator(environment: [:], home: flow.home.path) { _ in false },
            runner: { ProcessCommandRunner() }, terminal: flow.terminal, bundled: flow.cli.executable)
        #expect(setup.cliPath == flow.cli.executable.path && setup.cliSource == .bundled)
        await setup.checkQueue()
        setup.installTerminalCommand = false
        setup.selectedClients = [.opencode]
        var applied: GUISettings?
        setup.onApplied = { applied = $0 }
        await setup.confirm()
        #expect(applied?.cliSource == .bundled && applied?.cliPath == flow.cli.executable.path)
        #expect(flow.cli.calls() == [["status", "--json"], ["install", "opencode", "--global"], ["status", "--json"]])
        #expect(flow.homeIsEmpty, "the Terminal command was not chosen")
    }

    @Test func advancedMainWorktreeAndCustomExecutableAreExplicit() async throws {
        let flow = try SetupFixture(); defer { flow.cleanUp() }
        let setup = flow.model()
        setup.installTerminalCommand = false
        setup.selectedClients = []
        await setup.checkQueue()
        #expect(setup.plannedActions.first?.title == "Create a dedicated builder")
        setup.builderChoice = .mainWorktree
        #expect(setup.plannedActions.first?.title.contains("main worktree") == true)
        #expect(setup.plannedActions.first?.details.last?.contains("Edit it only") == true)
        try flow.cli.setStatus("paused", as: "after-init.json")
        await setup.confirm()
        #expect(flow.cli.calls().contains(["init", "--use-main-worktree"]))
        #expect(setup.registration == .registered(.mainWorktree))

        setup.useCustomCLI("/somewhere/else/xq")
        #expect(setup.cliSource == .custom && setup.cliPath == "/somewhere/else/xq")
        #expect(setup.registration == .unknown && setup.builderChoice == .dedicated && !setup.hasRun)
        #expect(setup.queueSetupMessage == nil && setup.existingQueueSettings == nil)
        setup.useBundledCLI()
        #expect(setup.cliSource == .bundled && setup.cliPath == flow.packaged.path)
    }

    @Test func aTerminalConflictIsReportedAndDoesNotBlockTheOtherSteps() async throws {
        let flow = try SetupFixture(registered: true); defer { flow.cleanUp() }
        try FileManager.default.createDirectory(at: flow.command.deletingLastPathComponent(), withIntermediateDirectories: true)
        try "#!/bin/sh\necho theirs\n".write(to: flow.command, atomically: true, encoding: .utf8)
        let setup = flow.model()
        setup.selectedClients = [.claude]
        await setup.checkQueue()
        #expect(!setup.terminalStatus.canRepair && !setup.installTerminalCommand, "the Terminal option is offered only when it can act")
        setup.installTerminalCommand = true
        #expect(setup.plannedNotes.first?.contains("different program") == true)
        await setup.confirm()
        #expect(setup.outcomes[.claude]?.isSuccess == true)
        #expect(setup.terminalOutcome == nil, "a conflicting command is not touched at all")
        #expect(try String(contentsOf: flow.command, encoding: .utf8) == "#!/bin/sh\necho theirs\n")
        #expect(!FileManager.default.fileExists(atPath: flow.home.appendingPathComponent(".zshenv").path))
    }

    @Test func failedAgentStepsAreOfferedAgainAndOthersAreNot() async throws {
        let flow = try SetupFixture(registered: true); defer { flow.cleanUp() }
        try flow.cli.write("xq install: conflict at \".claude/x\": existing file has different content\n", as: "install-claude.err")
        try flow.cli.write("1", as: "install-claude.code")
        let setup = flow.model()
        setup.selectedClients = [.claude, .opencode]
        setup.installTerminalCommand = false
        await setup.checkQueue()
        await setup.confirm()
        #expect(setup.outcomes[.claude]?.state == .conflict && setup.outcomes[.opencode]?.isSuccess == true)
        #expect(setup.plannedActions.map(\.kind) == [.agent(.claude)])

        try FileManager.default.removeItem(at: flow.cli.directory.appendingPathComponent("install-claude.err"))
        try FileManager.default.removeItem(at: flow.cli.directory.appendingPathComponent("install-claude.code"))
        await setup.confirm()
        #expect(setup.outcomes[.claude]?.isSuccess == true)
        #expect(flow.cli.calls().filter { $0 == ["install", "opencode", "--global"] }.count == 1)
        #expect(setup.plannedActions.isEmpty)
    }

    @Test func aQueueThatCannotBeReadBlocksConfirmationWithItsReason() async throws {
        let flow = try SetupFixture(); defer { flow.cleanUp() }
        try flow.cli.write("xq status: not a git repository\n", as: "fail-status")
        let setup = flow.model()
        await setup.checkQueue()
        guard case .unavailable(let message) = setup.registration else { Issue.record("\(setup.registration)"); return }
        #expect(message.contains("not a git repository") && !setup.canConfirm)
    }

    @Test func deletingTheTerminalCopyLeavesTheAppRunningAndRestoreIsExplicit() async throws {
        let flow = try SetupFixture(registered: true); defer { flow.cleanUp() }
        let setup = flow.model()
        await setup.checkQueue()
        await setup.confirm()
        #expect(setup.terminalStatus.isCurrent)
        try FileManager.default.removeItem(at: flow.command)

        // The GUI's own executable is unaffected and keeps answering.
        let queue = flow.cli.viewModel()
        await queue.refresh()
        #expect(queue.connectionError == nil && queue.status != nil)

        let model = TerminalCommandModel(installer: flow.terminal)
        #expect(model.needsRestore && model.actionTitle == "Restore Terminal Command")
        model.refresh()
        #expect(!FileManager.default.fileExists(atPath: flow.command.path), "refreshing only reads")
        await model.install()
        #expect(!model.needsRestore && model.status.isCurrent && model.lastOutcome?.isSuccess == true)
        #expect(FileManager.default.isExecutableFile(atPath: flow.command.path))
    }

    // MARK: Terminal choice copy

    @Test func theTerminalChoiceNamesWhatHappensAndWhenForAFirstInstall() throws {
        let flow = try SetupFixture(); defer { flow.cleanUp() }
        let status = flow.terminal.inspect()
        #expect(status.command == .notInstalled && status.isChoice)
        let on = status.choiceDetail(selected: true)
        #expect(on == "Available in new Terminal windows after you click Set Up on the next page.")
        #expect(!on.localizedCaseInsensitiveContains("not set up") && !on.localizedCaseInsensitiveContains("cannot"))
        #expect(status.choiceDetail(selected: false) == "Optional. Skipped for now. You can add it later in Settings.")
        // Looking at, and flipping, the choice writes nothing.
        let setup = flow.model()
        setup.installTerminalCommand = false
        setup.installTerminalCommand = true
        #expect(flow.homeIsEmpty)
    }

    @Test func theTerminalChoiceStaysTruthfulForInstalledOutdatedMissingAndConflictingCommands() async throws {
        let flow = try SetupFixture(registered: true); defer { flow.cleanUp() }
        #expect(await flow.terminal.apply().isSuccess)
        let installed = flow.terminal.inspect()
        #expect(installed.isCurrent && !installed.isChoice, "an installed command is a fact, not a control")
        #expect(installed.choiceDetail(selected: false) == "Set up. New Terminal windows can run xq.")

        // Deleted later: say it was removed and what Set Up does about it.
        try FileManager.default.removeItem(at: flow.command)
        let missing = flow.terminal.inspect()
        #expect(missing.command == .missing && missing.isChoice)
        #expect(missing.choiceDetail(selected: true) == "The Terminal command was removed. It will be restored after you click Set Up on the next page.")
        #expect(missing.choiceDetail(selected: false).hasPrefix("The Terminal command was removed. Optional."))

        // The packaged xq moved on: an update, never described as a first install.
        #expect(await flow.terminal.apply().isSuccess)
        try "#!/bin/sh\necho newer\n".write(to: flow.packaged, atomically: true, encoding: .utf8)
        let outdated = flow.terminal.inspect()
        #expect(outdated.command == .outdated && outdated.choiceDetail(selected: true).contains("It will be updated after you click Set Up"))
        #expect(outdated.choiceDetail(selected: false).contains("Skipped for now"))

        // Something else occupies the location: report it as it is, whatever the toggle says.
        try FileManager.default.removeItem(at: flow.command)
        try "#!/bin/sh\necho theirs\n".write(to: flow.command, atomically: true, encoding: .utf8)
        let conflict = flow.terminal.inspect()
        #expect(!conflict.isChoice)
        #expect(conflict.choiceDetail(selected: true) == conflict.summary && conflict.choiceDetail(selected: false) == conflict.summary)
    }

    @Test func aBuildWithoutAPackagedXQExplainsWhyThereIsNothingToChoose() throws {
        let flow = try SetupFixture(); defer { flow.cleanUp() }
        let bare = TerminalCommandInstaller(home: flow.home, source: nil, shell: .zsh, environment: [:], extraSearchDirectories: [])
        let status = bare.inspect()
        #expect(status.command == .sourceUnavailable && !status.isChoice)
        #expect(status.choiceDetail(selected: true) == "This copy of the app has no xq to install.")
    }
}
