import Foundation
import Testing
@testable import XQCore

@MainActor
@Suite struct AgentScopeTests {
    @Test func reviewScopeIsBindingEvenBeforeTheConfirmationTaskStarts() async throws {
        let flow = try SetupFixture(); defer { flow.cleanUp() }
        let setup = flow.model()
        setup.agentScope = .worktree
        setup.selectClient(.codex, selected: true)
        await setup.checkQueue()
        let reviewed = setup.agentSelection
        let confirm = Task { await setup.confirm(reviewedAgents: reviewed) }
        setup.agentScope = .account
        await confirm.value
        #expect(setup.reviewNotice != nil && !setup.hasRun)
        #expect(flow.cli.calls() == [["status", "--json"]] && flow.homeIsEmpty)
        #expect(setup.selectedClients == [.codex])
    }

    @Test func scopeChangeCannotRedirectRemainingInstalls() async throws {
        let flow = try SetupFixture(registered: true); defer { flow.cleanUp() }
        let gate = DelayedSetupReply(["install", "claude", "--global"])
        let setup = flow.model(runner: { gate })
        setup.selectClient(.codex, selected: true)
        setup.selectClient(.claude, selected: true)
        await setup.checkQueue()
        let confirm = Task { await setup.confirm() }
        await gate.waitForReply()
        setup.agentScope = .worktree
        await gate.deliver()
        await confirm.value
        #expect(flow.cli.calls() == [["status", "--json"], ["install", "claude", "--global"]])
        #expect(setup.reviewNotice != nil && setup.outcomes.isEmpty && !setup.isBusy && flow.homeIsEmpty)
    }

    @Test func changingScopeRequiresSeparateConsentAndSkipsExistingProjectHooks() async throws {
        let flow = try SetupFixture(registered: true); defer { flow.cleanUp() }
        let root = flow.cli.repository
        let skill = root.appendingPathComponent(".agents/skills/xcodequeue/SKILL.md")
        try FileManager.default.createDirectory(at: skill.deletingLastPathComponent(), withIntermediateDirectories: true)
        try "custom skill".write(to: skill, atomically: true, encoding: .utf8)
        let setup = SetupViewModel(settings: flow.cli.settings,
            locator: ExecutableLocator(environment: [:], home: flow.home.path) { $0 == "/usr/bin/codex" },
            terminal: flow.terminal, bundled: flow.packaged)
        setup.installTerminalCommand = false
        await setup.inspectAgents()
        await setup.checkQueue()
        #expect(setup.selectedClients.isEmpty && setup.integrationHint(for: .codex) == "In worktree")
        #expect(setup.needsWorktreeInspection && setup.migration(for: .codex) == nil)
        setup.selectClient(.codex, selected: true)
        #expect(setup.plannedNotes.contains { $0.contains("twice") })
        await setup.confirm()
        #expect(setup.plannedActions.isEmpty)
        setup.agentScope = .worktree
        #expect(setup.plannedNotes.isEmpty && setup.plannedActions.isEmpty)
        #expect(setup.outcomes.isEmpty && !setup.canConfirm)
        setup.selectClient(.codex, selected: true)
        #expect(setup.canConfirm && setup.plannedActions.count == 1)
        #expect(flow.cli.calls().filter { $0.first == "install" } == [["install", "codex", "--global"]])
        #expect(try String(contentsOf: skill, encoding: .utf8) == "custom skill")
    }

    @Test func lateInspectionCannotOverrideAnExplicitChoice() async throws {
        let flow = try SetupFixture(); defer { flow.cleanUp() }
        let gate = DelayedSetupReply(["agents", "--json"])
        let setup = flow.model(runner: { gate })
        let inspect = Task { await setup.inspectAgents() }
        await gate.waitForReply()
        setup.selectClient(.opencode, selected: true)
        await gate.deliver()
        await inspect.value
        #expect(setup.selectedClients == [.opencode])
        #expect(flow.homeIsEmpty && flow.cli.calls() == [["agents", "--json"]])
    }

    @Test func fastReviewWaitsForFileInspectionAndNeverClaimsAPartialListIsComplete() async throws {
        let flow = try SetupFixture(registered: true); defer { flow.cleanUp() }
        let gate = DelayedSetupReply(["agents", "--json"])
        let setup = flow.model(runner: { gate })
        setup.installTerminalCommand = false
        setup.selectClient(.codex, selected: true)
        await setup.checkQueue()
        let inspect = Task { await setup.inspectAgents() }
        await gate.waitForReply()
        setup.goForward()
        #expect(setup.checkingAgents && !setup.canConfirm)
        await setup.confirm()
        #expect(!setup.hasRun && flow.homeIsEmpty)
        await gate.deliver()
        await inspect.value
        #expect(!setup.checkingAgents && setup.selectedClients == [.codex])
        let action = try #require(setup.reviewActions.first)
        #expect(action.files.isEmpty && action.details.contains { $0.contains("could not list") })
        #expect(flow.cli.calls() == [["status", "--json"], ["agents", "--json"]])
    }
}
