import Foundation
import Testing
@testable import XQCore

private struct InitializeDuringStatus: CommandRunning {
    let nested: URL

    func run(executable: URL, arguments: [String], workingDirectory: URL,
             timeout: TimeInterval) async throws -> CommandResult {
        let response = try await ProcessCommandRunner().run(
            executable: executable, arguments: arguments, workingDirectory: workingDirectory, timeout: timeout)
        if arguments == ["status", "--json"], !FileManager.default.fileExists(atPath: nested.path + "/.git/HEAD") {
            try FakeCLI.initializeGit(at: nested)
        }
        return response
    }
}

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
            try FakeCLI.initializeGit(at: cli.directory)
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
            try FakeCLI.initializeGit(at: cli.repository)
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

    @Test(arguments: Action.allCases, [false, true])
    func initializingAnExistingEmptyMarkerCannotRetargetDispatch(action: Action, pollFirst: Bool) async throws {
        let cli = try FakeCLI.controlQueue(); defer { cli.cleanUp() }
        let nested = cli.repository.appendingPathComponent("Nested")
        try FileManager.default.createDirectory(at: nested.appendingPathComponent(".git"), withIntermediateDirectories: true)
        try cli.setStatus(action.fixture)
        var settings = cli.settings
        settings.repositoryPath = nested.path
        let model = QueueViewModel(settings: settings)
        await model.poll()
        try #require(model.canPause || model.canResume)
        #expect(model.snapshot?.worktreePath == cli.repository.resolvingSymlinksInPath().path)
        let button = QueueDispatchControls(model)
        let marker = try #require(model.snapshot?.controlWorktree)
        try FakeCLI.initializeGit(at: nested)
        #expect(marker == SetupWorktree(nested.path))
        if pollFirst { await model.poll() }
        await action.send(button)
        #expect(!button.isCurrent && model.actionError == XQError.worktreeChanged.errorDescription)
        #expect(model.snapshot?.worktreePath == nested.resolvingSymlinksInPath().path)
        #expect(cli.calls() == [["status", "--json"], ["status", "--json"]])
        await action.send(QueueDispatchControls(model))
        #expect(cli.calls().suffix(2) == [[action.rawValue], ["status", "--json"]])
    }

    @Test func firstPollCannotPairAParentResponseWithANewNestedRepository() async throws {
        let cli = try FakeCLI.controlQueue(); defer { cli.cleanUp() }
        let nested = cli.repository.appendingPathComponent("Nested")
        try FileManager.default.createDirectory(at: nested.appendingPathComponent(".git"), withIntermediateDirectories: true)
        try cli.setStatus("paused")
        var settings = cli.settings
        settings.repositoryPath = nested.path
        let model = QueueViewModel(settings: settings, runner: { InitializeDuringStatus(nested: nested) })
        await model.poll()
        #expect(model.connectionError == .worktreeChanged && model.snapshot == nil)
        #expect(!model.canResume && !model.canPause)
        await model.poll()
        #expect(model.connectionError == nil && model.canResume)
        #expect(model.snapshot?.worktreePath == nested.resolvingSymlinksInPath().path)
        #expect(cli.calls() == [["status", "--json"], ["status", "--json"]])
    }

    enum PrimaryChange: CaseIterable { case redirect, redirectThenPoll, replacementAtSamePath }

    @Test(arguments: Action.allCases, PrimaryChange.allCases)
    func linkedWorktreeKeepsItsMarkerWhenTheCommonDirectoryChanges(action: Action, change: PrimaryChange) async throws {
        let cli = try FakeCLI.controlQueue(); defer { cli.cleanUp() }
        let other = try FakeCLI.controlQueue(); defer { other.cleanUp() }
        let fm = FileManager.default
        let linked = cli.directory.appendingPathComponent("Task worktree")
        try fm.createDirectory(at: linked, withIntermediateDirectories: false)
        // Both primaries have the same administrative worktree name.
        // The linked checkout, its .git file and the status JSON never change.
        for repo in [cli.repository, other.repository] {
            let admin = repo.appendingPathComponent(".git/worktrees/task")
            try fm.createDirectory(at: admin, withIntermediateDirectories: true)
            try "ref: refs/heads/task\n".write(to: admin.appendingPathComponent("HEAD"), atomically: true, encoding: .utf8)
            try "../..\n".write(to: admin.appendingPathComponent("commondir"), atomically: true, encoding: .utf8)
        }
        let marker = linked.appendingPathComponent(".git")
        try "gitdir: \(cli.repository.path)/.git/worktrees/task\n".write(to: marker, atomically: true, encoding: .utf8)
        try cli.setStatus(action.fixture)
        var settings = cli.settings
        settings.repositoryPath = linked.path
        let model = QueueViewModel(settings: settings)
        await model.poll()
        try #require(model.canPause || model.canResume)
        let button = QueueDispatchControls(model)
        let original = try #require(model.snapshot?.controlWorktree)
        try fm.moveItem(at: cli.repository, to: cli.directory.appendingPathComponent("saved primary"))
        if change == .replacementAtSamePath {
            try fm.moveItem(at: other.repository, to: cli.repository)
        } else {
            try fm.createSymbolicLink(at: cli.repository, withDestinationURL: other.repository)
        }
        #expect(original == SetupWorktree(linked.path))
        if change == .redirectThenPoll { await model.poll() }
        await action.send(button)
        #expect(!button.isCurrent && model.actionError == XQError.worktreeChanged.errorDescription)
        #expect(cli.calls() == [["status", "--json"], ["status", "--json"]])
        await action.send(QueueDispatchControls(model))
        #expect(cli.calls().suffix(2) == [[action.rawValue], ["status", "--json"]])
    }

    @Test func aMarkerGitCannotVerifyDoesNotGrantDispatch() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        try "gitdir: ../missing\n".write(to: cli.repository.appendingPathComponent(".git"),
                                         atomically: true, encoding: .utf8)
        try cli.setStatus("paused")
        let model = cli.viewModel()
        await model.poll()
        #expect(model.status?.paused == true && model.snapshot?.controlWorktree != nil)
        #expect(!model.canResume && !model.canPause)
        await model.resume()
        #expect(model.actionError?.contains("worktree") == true)
        #expect(cli.calls() == [["status", "--json"]])
    }
}
