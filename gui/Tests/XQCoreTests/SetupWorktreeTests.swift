import Foundation
import Testing
@testable import XQCore

/// A link in one worktree points at a subfolder in another. The CLI records
/// every working directory so the preview can be checked against actual use.
private struct LinkedSelection {
    let source: SetupFixture
    let destination: SetupFixture
    var link: URL { source.cli.repository.appendingPathComponent("link") }
    var root: String { destination.cli.repository.resolvingSymlinksInPath().path }
    var folder: URL { destination.cli.repository.appendingPathComponent("Sources") }

    init(registered: Bool = false) throws {
        source = try SetupFixture(registered: registered)
        destination = try SetupFixture(registered: true)
        try FileManager.default.createDirectory(at: folder, withIntermediateDirectories: false)
        try FileManager.default.createSymbolicLink(at: link, withDestinationURL: folder)
    }

    func redirect() throws {
        try FileManager.default.removeItem(at: link)
        try FileManager.default.createSymbolicLink(at: link, withDestinationURL: source.cli.repository)
    }

    func cleanUp() {
        source.cleanUp()
        destination.cleanUp()
    }
}

@MainActor
@Suite struct SetupWorktreeTests {
    @Test func relativeParentAfterSymlinkUsesTheSameRootAsGit() async throws {
        let selection = try LinkedSelection(); defer { selection.cleanUp() }
        let depth = FileManager.default.currentDirectoryPath.split(separator: "/").count
        let relative = String(repeating: "../", count: depth) + selection.link.path.dropFirst() + "/.."
        let setup = selection.source.model()
        setup.repositoryPath = relative
        setup.installTerminalCommand = false
        setup.selectedClients = [.codex]
        try selection.source.cli.setStatus("idle", as: "after-init.json")
        await setup.checkQueue()
        #expect(setup.scope?.root == selection.root)
        await setup.confirm()
        #expect(setup.outcomes[.codex]?.isSuccess == true)
        #expect(selection.source.cli.cwds().allSatisfy {
            URL(fileURLWithPath: $0).resolvingSymlinksInPath().path == selection.root
        })
    }

    @Test func previewCommandsAndAdoptionUseTheSamePhysicalWorktree() async throws {
        let selection = try LinkedSelection(); defer { selection.cleanUp() }
        let setup = selection.source.model()
        setup.agentScope = .worktree
        setup.repositoryPath = selection.link.path
        setup.installTerminalCommand = false
        setup.selectedClients = [.codex]
        var applied: GUISettings?
        setup.onApplied = { applied = $0 }
        try selection.source.cli.setStatus("idle", as: "after-init.json")

        await setup.checkQueue()
        #expect(setup.scope?.root == selection.root && setup.scope?.isSubfolder == true)
        let action = try #require(setup.plannedActions.first { $0.kind == .agent(.codex) })
        #expect(action.details.first?.contains(selection.root) == true)
        await setup.confirm()
        #expect(selection.source.cli.calls().contains(["init"]) && setup.outcomes[.codex]?.isSuccess == true)
        #expect(selection.source.cli.cwds().allSatisfy {
            URL(fileURLWithPath: $0).resolvingSymlinksInPath().path == selection.root
        })
        #expect(applied?.repositoryPath == selection.root)
        #expect(setup.existingQueueSettings?.repositoryPath == selection.root)
    }

    @Test(arguments: ["newQueue", "agentOnly", "terminalOnly"])
    func aRedirectAfterReviewStopsEveryWrite(_ plan: String) async throws {
        let selection = try LinkedSelection(registered: plan != "newQueue"); defer { selection.cleanUp() }
        let setup = selection.source.model()
        setup.agentScope = .worktree
        setup.repositoryPath = selection.link.path
        setup.installTerminalCommand = plan == "terminalOnly"
        setup.selectedClients = plan == "agentOnly" ? [.claude] : []
        var applied = false
        setup.onApplied = { _ in applied = true }
        await setup.checkQueue()
        setup.goForward()
        #expect(setup.canConfirm)
        try selection.redirect()
        await setup.confirm()
        #expect(selection.source.cli.calls() == [["status", "--json"]] && selection.source.homeIsEmpty)
        #expect(!setup.isBusy && !setup.canConfirm && setup.existingQueueSettings == nil && !applied)
        guard case .unavailable(let reason) = setup.registration else {
            Issue.record("Expected an actionable warning when the worktree changed")
            return
        }
        #expect(reason.contains("Refresh"))
        await setup.checkQueue()
        #expect(setup.canConfirm && setup.scope?.root == selection.source.cli.repository.resolvingSymlinksInPath().path)
    }

    @Test(arguments: [["status", "--json"], ["init"], ["install", "claude", "--global"], ["install", "codex", "--global"]])
    func aRedirectWhileACommandIsRunningStopsTheRemainingPlan(_ delayed: [String]) async throws {
        let selection = try LinkedSelection(); defer { selection.cleanUp() }
        let gate = DelayedSetupReply(delayed, skip: delayed.first == "status" ? 1 : 0)
        let setup = selection.source.model(runner: { gate })
        setup.repositoryPath = selection.link.path
        setup.selectedClients = [.claude, .codex]
        var applied = false
        setup.onApplied = { _ in applied = true }
        try selection.source.cli.setStatus("idle", as: "after-init.json")
        await setup.checkQueue()
        let submitted = Task { await setup.confirm() }
        await gate.waitForReply()
        try selection.redirect()
        await gate.deliver()
        await submitted.value
        #expect(selection.source.cli.calls().last == delayed)
        #expect(selection.source.cli.cwds().allSatisfy {
            URL(fileURLWithPath: $0).resolvingSymlinksInPath().path == selection.root
        })
        #expect(selection.source.homeIsEmpty && !applied && !setup.isBusy && !setup.canConfirm)
        #expect(setup.existingQueueSettings == nil && setup.outcomes.isEmpty)
    }

    @Test func replacingTheWorktreeAtTheSamePathInvalidatesThePlan() async throws {
        let flow = try SetupFixture(registered: true); defer { flow.cleanUp() }
        let setup = flow.model()
        setup.selectedClients = [.claude]
        await setup.checkQueue()
        let original = flow.cli.repository
        try FileManager.default.moveItem(at: original, to: flow.cli.directory.appendingPathComponent("old"))
        try FileManager.default.createDirectory(at: original.appendingPathComponent(".git"), withIntermediateDirectories: true)
        await setup.confirm()
        #expect(flow.cli.calls() == [["status", "--json"]] && flow.homeIsEmpty && !setup.canConfirm)
    }

    @Test func adoptionRechecksThePhysicalWorktreeWhenClicked() async throws {
        let selection = try LinkedSelection(registered: true); defer { selection.cleanUp() }
        let setup = selection.source.model()
        setup.agentScope = .worktree
        setup.repositoryPath = selection.link.path
        await setup.checkQueue()
        #expect(setup.existingQueueSettings?.repositoryPath == selection.root)
        try selection.redirect()
        #expect(setup.settingsForAdoption() == nil && setup.existingQueueSettings == nil)
        #expect(selection.source.cli.calls() == [["status", "--json"]] && selection.source.homeIsEmpty)
    }

    @Test func brokenLinksAndMissingChildrenCannotInheritAnAncestorRepository() throws {
        let selection = try LinkedSelection(); defer { selection.cleanUp() }
        try FileManager.default.removeItem(at: selection.folder)
        #expect(WorktreeScope.resolve(selection.link.path) == nil)
        #expect(WorktreeScope.resolve(selection.source.cli.repository.appendingPathComponent("missing").path) == nil)
    }
}
