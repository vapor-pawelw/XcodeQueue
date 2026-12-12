import Foundation
import Testing
@testable import XQCore

@MainActor
@Suite struct QueueDispatchTests {
    enum Action: String, CaseIterable {
        case pause, resume

        var fixture: String { self == .pause ? "idle" : "paused" }

        @MainActor func send(_ controls: QueueDispatchControls) async {
            switch self {
            case .pause: await controls.pause()
            case .resume: await controls.resume()
            }
        }
    }

    @Test(arguments: Action.allCases)
    func aCurrentButtonRechecksWhetherDispatchAlreadyChanged(action: Action) async throws {
        let cli = try FakeCLI.controlQueue(); defer { cli.cleanUp() }
        try cli.setStatus(action.fixture)
        let model = cli.viewModel()
        await model.refresh()
        let displayed = QueueDispatchControls(model)
        try cli.setStatus(action == .pause ? "paused" : "idle")
        await model.poll()
        #expect(displayed.isCurrent)
        await action.send(displayed)
        #expect(model.actionError == nil)
        #expect(cli.calls() == [["status", "--json"], ["status", "--json"]])
    }

    @Test(arguments: Action.allCases, [true, false])
    func returningToTheSameSettingsDoesNotReviveAButton(action: Action, switchRepository: Bool) async throws {
        let cli = try FakeCLI.controlQueue(); defer { cli.cleanUp() }
        let other = try FakeCLI.controlQueue(); defer { other.cleanUp() }
        for queue in [cli, other] { try queue.setStatus(action.fixture) }
        let model = cli.viewModel()
        await model.refresh()
        let displayed = QueueDispatchControls(model)
        var changed = model.settings
        if switchRepository { changed.repositoryPath = other.repository.path }
        else { changed.cliPath = other.executable.path }
        model.updateSettings(changed)
        await model.poll()
        model.updateSettings(cli.settings)
        await model.poll()
        #expect(model.settings == cli.settings && model.connectionError == nil)
        #expect(!displayed.isCurrent)
        await action.send(displayed)
        #expect(model.actionError?.contains("try again") == true)
        #expect((cli.calls() + other.calls()).allSatisfy { $0 == ["status", "--json"] })
        await action.send(QueueDispatchControls(model))
        #expect(model.actionError == nil)
        #expect(cli.calls().suffix(2) == [[action.rawValue], ["status", "--json"]])
    }

    enum Change: CaseIterable { case redirect, nestedMarkerRemoved, markerReplaced }

    @Test(arguments: Action.allCases, Change.allCases)
    func aWorktreeChangeRejectsTheClickBeforeAndAfterRefresh(action: Action, change: Change) async throws {
        let cli = try FakeCLI.controlQueue(); defer { cli.cleanUp() }
        let other = try FakeCLI.controlQueue(); defer { other.cleanUp() }
        let fm = FileManager.default
        let link = cli.directory.appendingPathComponent("current")
        let marker = cli.repository.appendingPathComponent(".git")
        let subfolder = cli.repository.appendingPathComponent("Sources")
        try fm.createDirectory(at: subfolder, withIntermediateDirectories: false)
        try fm.createSymbolicLink(at: link, withDestinationURL: subfolder)
        if change == .nestedMarkerRemoved {
            try fm.createDirectory(at: cli.directory.appendingPathComponent(".git"), withIntermediateDirectories: false)
        }
        try cli.setStatus(action.fixture)
        var settings = cli.settings
        settings.repositoryPath = link.path
        let model = QueueViewModel(settings: settings)
        await model.refresh()
        let displayed = QueueDispatchControls(model)
        let original = try #require(model.snapshot?.controlWorktree)
        #expect(original.scope.isSubfolder)
        switch change {
        case .redirect:
            try fm.removeItem(at: link)
            try fm.createSymbolicLink(at: link, withDestinationURL: other.repository)
        case .nestedMarkerRemoved:
            try fm.removeItem(at: marker)
        case .markerReplaced:
            try fm.moveItem(at: marker, to: cli.directory.appendingPathComponent("old marker"))
            try fm.createDirectory(at: marker, withIntermediateDirectories: false)
        }
        // The first click races the next poll. The second uses the same
        // captured control after the new root has returned identical status.
        await action.send(displayed)
        #expect(model.actionError == XQError.worktreeChanged.errorDescription)
        let replacement = try #require(model.snapshot?.controlWorktree)
        #expect(replacement != original && !displayed.isCurrent)
        model.clearActionError()
        await action.send(displayed)
        #expect(model.actionError == XQError.worktreeChanged.errorDescription)
        #expect(cli.calls() == [["status", "--json"], ["status", "--json"]])
        await action.send(QueueDispatchControls(model))
        #expect(model.actionError == nil)
        #expect(cli.calls().suffix(2) == [[action.rawValue], ["status", "--json"]])
        let directories = cli.cwds().suffix(2).map { URL(fileURLWithPath: $0).resolvingSymlinksInPath().path }
        #expect(directories == [replacement.scope.root, replacement.scope.root])
    }

    @Test(arguments: Action.allCases)
    func refusalSurvivesAFailedRefreshAndReconnectRequiresANewButton(action: Action) async throws {
        let cli = try FakeCLI.controlQueue(); defer { cli.cleanUp() }
        try cli.setStatus(action.fixture)
        let model = cli.viewModel()
        await model.refresh()
        let displayed = QueueDispatchControls(model)
        let marker = cli.repository.appendingPathComponent(".git")
        let saved = cli.directory.appendingPathComponent("saved marker")
        try FileManager.default.moveItem(at: marker, to: saved)
        try cli.write("not a Git repository", as: "fail-status")
        await action.send(displayed)
        #expect(model.actionError == XQError.worktreeChanged.errorDescription)
        #expect(model.connectionError == .commandFailed(command: "status", exitCode: 1, stderr: "not a Git repository"))
        #expect(!model.canPause && !model.canResume && model.editSafety == nil)
        let disconnected = QueueDispatchControls(model)
        try FileManager.default.moveItem(at: saved, to: marker)
        try FileManager.default.removeItem(at: cli.directory.appendingPathComponent("fail-status"))
        await model.refresh()
        #expect(model.connectionError == nil)
        for stale in [displayed, disconnected] {
            #expect(!stale.isCurrent)
            model.clearActionError()
            await action.send(stale)
            #expect(model.actionError != nil)
        }
        #expect(cli.calls().allSatisfy { $0 == ["status", "--json"] })
        let current = QueueDispatchControls(model)
        await model.poll()
        #expect(current.isCurrent)
        await action.send(current)
        #expect(model.actionError == nil)
        #expect(cli.calls().suffix(2) == [[action.rawValue], ["status", "--json"]])
    }

    @Test(arguments: Action.allCases)
    func statusWithoutAGitMarkerCannotAuthorizeDispatch(action: Action) async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        try cli.setStatus(action.fixture)
        let model = cli.viewModel()
        await model.refresh()
        #expect(model.status != nil && model.snapshot?.controlWorktree == nil)
        #expect(!model.canPause && !model.canResume)
        await action.send(QueueDispatchControls(model))
        #expect(model.actionError?.contains("worktree") == true)
        model.clearActionError()
        if action == .pause { await model.pause() } else { await model.resume() }
        #expect(model.actionError?.contains("worktree") == true)
        #expect(cli.calls() == [["status", "--json"]])
    }
}
