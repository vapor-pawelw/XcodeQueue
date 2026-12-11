import Foundation
import Testing
@testable import XQCore

/// The streamlined flow: choose, review, one confirmation. A fake `xq` records the
/// calls and a disposable HOME holds the Terminal command.
private struct Flow {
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

    @MainActor func model() -> SetupViewModel {
        SetupViewModel(
            settings: cli.settings, locator: ExecutableLocator(environment: [:], home: home.path) { _ in false },
            terminal: terminal, bundled: packaged)
    }
}

@MainActor
@Suite struct SetupFlowTests {
    @Test func openingPagingAndSkippingWriteNothing() async throws {
        let flow = try Flow(); defer { flow.cleanUp() }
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
        let flow = try Flow(); defer { flow.cleanUp() }
        let setup = flow.model()
        setup.selectedClients = [.claude, .codex]
        var applied: [GUISettings] = []
        setup.onApplied = { applied.append($0) }

        await setup.checkQueue()
        #expect(setup.registration == .unregistered)
        #expect(setup.plannedActions.map(\.kind) == [.queue, .agent(.claude), .agent(.codex), .terminal])
        #expect(setup.plannedActions.last?.details == ["Copy xq to ~/.local/bin/xq", "Put ~/.local/bin first on PATH in ~/.zshenv and ~/.zprofile (new Terminal windows and agent hooks)"])
        #expect(flow.cli.calls() == [["status", "--json"]], "planning only reads")
        #expect(flow.homeIsEmpty)

        try FileManager.default.removeItem(at: flow.cli.directory.appendingPathComponent("fail-status"))
        try flow.cli.setStatus("idle")
        await setup.confirm()

        #expect(flow.cli.calls() == [
            ["status", "--json"], ["init"], ["install", "claude"], ["install", "codex"], ["status", "--json"],
        ], "dedicated builder by default, one install per client, queue read again")
        #expect(setup.hasRun && setup.registration == .registered(.dedicated))
        #expect(setup.outcomes[.claude]?.isSuccess == true && setup.outcomes[.codex]?.isSuccess == true)
        #expect(setup.terminalOutcome?.isSuccess == true && setup.terminalStatus.isCurrent)
        #expect(FileManager.default.isExecutableFile(atPath: flow.command.path))
        #expect(applied.count == 1 && applied[0].cliSource == .custom, "settings handed back once")
        #expect(setup.plannedActions.isEmpty, "everything chosen is done")
        await setup.confirm()
        #expect(flow.cli.calls().count == 5, "nothing left to do, so confirming again runs nothing")
    }

    @Test func settingsHandedBackUseTheBundledCopyByDefault() async throws {
        let flow = try Flow(registered: true); defer { flow.cleanUp() }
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
        #expect(flow.cli.calls() == [["status", "--json"], ["install", "opencode"], ["status", "--json"]])
        #expect(flow.homeIsEmpty, "the Terminal command was not chosen")
    }

    @Test func advancedMainWorktreeAndCustomExecutableAreExplicit() async throws {
        let flow = try Flow(); defer { flow.cleanUp() }
        let setup = flow.model()
        setup.installTerminalCommand = false
        setup.selectedClients = []
        await setup.checkQueue()
        #expect(setup.plannedActions.first?.title == "Create a dedicated builder")
        setup.useMainWorktree = true
        #expect(setup.plannedActions.first?.title == "Register this checkout as the builder")
        try FileManager.default.removeItem(at: flow.cli.directory.appendingPathComponent("fail-status"))
        try flow.cli.setStatus("idle")
        await setup.confirm()
        #expect(flow.cli.calls().contains(["init", "--use-main-worktree"]))

        setup.useCustomCLI("/somewhere/else/xq")
        #expect(setup.cliSource == .custom && setup.cliPath == "/somewhere/else/xq")
        setup.useBundledCLI()
        #expect(setup.cliSource == .bundled && setup.cliPath == flow.packaged.path)
    }

    @Test func aTerminalConflictIsReportedAndDoesNotBlockTheOtherSteps() async throws {
        let flow = try Flow(registered: true); defer { flow.cleanUp() }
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
        let flow = try Flow(registered: true); defer { flow.cleanUp() }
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
        #expect(flow.cli.calls().filter { $0 == ["install", "opencode"] }.count == 1)
        #expect(setup.plannedActions.isEmpty)
    }

    @Test func aQueueThatCannotBeReadBlocksConfirmationWithItsReason() async throws {
        let flow = try Flow(); defer { flow.cleanUp() }
        try flow.cli.write("xq status: not a git repository\n", as: "fail-status")
        let setup = flow.model()
        await setup.checkQueue()
        guard case .unavailable(let message) = setup.registration else { Issue.record("\(setup.registration)"); return }
        #expect(message.contains("not a git repository") && !setup.canConfirm)
    }

    @Test func deletingTheTerminalCopyLeavesTheAppRunningAndRestoreIsExplicit() async throws {
        let flow = try Flow(registered: true); defer { flow.cleanUp() }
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
}
