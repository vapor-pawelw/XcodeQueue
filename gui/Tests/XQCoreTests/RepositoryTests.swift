import Foundation
import Testing
@testable import XQCore

private struct RepositorySandbox {
    let cli: FakeCLI
    let domain = "xq-repositories-\(UUID().uuidString)"
    let defaults: UserDefaults

    init() throws {
        cli = try FakeCLI()
        defaults = UserDefaults(suiteName: domain)!
    }

    func cleanUp() {
        defaults.removePersistentDomain(forName: domain)
        cli.cleanUp()
    }

    func folder(_ name: String) throws -> String {
        let url = cli.directory.appendingPathComponent(name, isDirectory: true)
        try FileManager.default.createDirectory(at: url, withIntermediateDirectories: true)
        return url.resolvingSymlinksInPath().path
    }

    func save(_ path: String) {
        var settings = cli.settings
        settings.repositoryPath = path
        settings.save(to: defaults, arguments: [], environment: [:])
    }

    var recent: [RecentRepository] {
        RecentRepository.load(current: defaults.string(forKey: "xq.repositoryPath") ?? "", from: defaults)
    }
}

@MainActor
private final class ActionProbe: CommandRunning {
    var onPause: (() throws -> Void)?
    let status: Data

    init(status: Data) { self.status = status }

    func run(executable: URL, arguments: [String], workingDirectory: URL, timeout: TimeInterval) async throws -> CommandResult {
        if arguments == ["pause"] { try onPause?() }
        return CommandResult(exitCode: 0, stdout: status, stderr: Data(), truncated: false, timedOut: false)
    }
}

/// Run both Git and the optional real xq with no inherited repository or state paths.
private struct PrivateHomeRunner: CommandRunning {
    let home: String

    func run(executable: URL, arguments: [String], workingDirectory: URL, timeout: TimeInterval) async throws -> CommandResult {
        try await ProcessCommandRunner().run(
            executable: URL(fileURLWithPath: "/usr/bin/env"),
            arguments: ["-i", "HOME=\(home)", "GIT_CONFIG_NOSYSTEM=1", "PATH=/usr/bin:/bin", executable.path] + arguments,
            workingDirectory: workingDirectory, timeout: timeout)
    }
}

@MainActor
@Suite struct RepositoryTests {
    @Test func recentTitlesUseOnlyTheNecessaryParentComponents() throws {
        let box = try RepositorySandbox(); defer { box.cleanUp() }
        let first = try box.folder("Team One/ios/Project")
        let second = try box.folder("Team Two/ios/Project")
        let third = try box.folder("mac/Project")
        let other = try box.folder("Other App")
        for path in [first, second, third, other] { box.save(path) }
        #expect(box.recent.map(\.title) == [
            "Other App", "Project — mac", "Project — Team Two/ios", "Project — Team One/ios"
        ])
        #expect(box.recent.map(\.isCurrent) == [true, false, false, false])
        box.save(first)
        #expect(box.recent.map(\.path) == [first, other, third, second])
    }

    @Test func historyIsBoundedAndClearNeverRestoresTheLastSavedFolder() throws {
        let box = try RepositorySandbox(); defer { box.cleanUp() }
        let paths = try (1...10).map { try box.folder("Project \($0)") }
        // An older version saved a directory before Open Recent existed.
        box.defaults.set(paths[0], forKey: "xq.repositoryPath")
        #expect(box.recent.isEmpty)
        box.save(paths[1])
        #expect(box.recent.map(\.path) == [paths[1], paths[0]])
        for path in paths.dropFirst(2) { box.save(path) }
        #expect(box.recent.map(\.path) == Array(paths.suffix(8).reversed()))
        RecentRepository.clear(in: box.defaults)
        #expect(box.recent.isEmpty)
        #expect(box.defaults.string(forKey: "xq.repositoryPath") == paths.last)
        #expect(box.defaults.string(forKey: "xq.cliPath") == box.cli.executable.path)
        box.save(paths[9])
        #expect(box.recent.isEmpty)
        box.save(paths[2])
        #expect(box.recent.map(\.path) == [paths[2]])
    }

    @Test func aliasesAndEquivalentSelectionsKeepTheSameQueueAndSelection() async throws {
        let box = try RepositorySandbox(); defer { box.cleanUp() }
        let folder = box.cli.repository
        let link = box.cli.directory.appendingPathComponent("Symlink with spaces")
        let alias = box.cli.directory.appendingPathComponent("Finder alias")
        try FileManager.default.createSymbolicLink(at: link, withDestinationURL: folder)
        let bookmark = try folder.bookmarkData(options: .suitableForBookmarkFile)
        try URL.writeBookmarkData(bookmark, to: alias)
        box.save(folder.path)
        box.save(link.path)
        box.save(alias.path)
        #expect(box.recent.map(\.path) == [folder.resolvingSymlinksInPath().path])
        #expect(box.recent.first?.isCurrent == true)

        try box.cli.setStatus("active")
        let model = box.cli.viewModel()
        await model.refresh()
        model.selectedJobID = "job-2"
        let original = model.snapshot
        let initialCalls = box.cli.calls()
        RecentRepository.clear(in: box.defaults)
        for path in [folder.path, folder.path + "/./", link.path, alias.path] {
            try model.openRepository(at: path, defaults: box.defaults)
        }
        #expect(model.snapshot == original && model.selectedJobID == "job-2")
        #expect(box.cli.calls() == initialCalls)
        #expect(box.recent.isEmpty)
    }

    @Test func unavailableRecentOrFileDoesNotDisplaceTheCurrentQueue() throws {
        let box = try RepositorySandbox(); defer { box.cleanUp() }
        let removed = try box.folder("Disconnected volume/Project")
        box.save(removed)
        box.save(box.cli.repository.path)
        let recent = box.recent
        try FileManager.default.removeItem(atPath: removed)
        let model = box.cli.viewModel()
        for path in [removed, box.cli.executable.path, ""] {
            #expect(throws: XQError.repositoryUnavailable(path: path)) {
                try model.openRepository(at: path, defaults: box.defaults)
            }
        }
        #expect(model.settings == box.cli.settings)
        #expect(box.defaults.string(forKey: "xq.repositoryPath") == box.cli.repository.path)
        #expect(box.recent == recent)
        #expect(box.cli.calls().isEmpty)
    }

    @Test(arguments: [true, false])
    func resolvingAnOverrideEditingAndRefreshingLeavePreferencesAlone(useArguments: Bool) async throws {
        let box = try RepositorySandbox(); defer { box.cleanUp() }
        let injected = box.cli.repository.path
        let arguments = useArguments ? ["app", "--repo", injected, "--xq-path", box.cli.executable.path] : []
        let environment = useArguments ? [:] : ["XQ_REPOSITORY": injected, "XQ_CLI_PATH": box.cli.executable.path]
        let settings = GUISettings.resolve(arguments: arguments, environment: environment, defaults: box.defaults)
        var draft = settings
        draft.repositoryPath = try box.folder("Edited then cancelled")
        let model = QueueViewModel(settings: settings)
        try box.cli.setStatus("active")
        await model.refresh()
        await model.refresh()
        #expect(model.settings.repositoryPath == injected && draft != model.settings)
        #expect(box.recent.isEmpty)
        #expect(box.defaults.persistentDomain(forName: box.domain)?.isEmpty != false)
        settings.save(to: box.defaults, arguments: arguments, environment: environment)
        #expect(box.defaults.persistentDomain(forName: box.domain)?.isEmpty != false)

        try model.openRepository(at: draft.repositoryPath, defaults: box.defaults)
        try await waitForRead(model)
        #expect(box.recent.map(\.path) == [draft.repositoryPath])
        #expect(box.defaults.string(forKey: "xq.cliPath") == nil)
        #expect(model.settings.cliSource == .launchOverride)
    }

    @Test func switchingFromAnActiveJobToALinkedWorktreeOnlyReadsStatusAndLogs() async throws {
        let box = try RepositorySandbox(); defer { box.cleanUp() }
        let cli = box.cli
        let linked = try box.folder("Task worktree")
        try FileManager.default.createDirectory(at: cli.repository.appendingPathComponent(".git"), withIntermediateDirectories: true)
        try "gitdir: ../repo dir/.git/worktrees/task".write(toFile: linked + "/.git", atomically: true, encoding: .utf8)
        try cli.setStatus("active")
        try cli.write("Compiling\n", as: "logs.txt")
        box.save(cli.repository.path)
        let model = cli.viewModel()
        await model.refresh()
        #expect(model.activeJob != nil && model.canSwitchRepository)
        try model.openRepository(at: linked, defaults: box.defaults)
        try await waitForRead(model)
        #expect(model.snapshot?.worktreePath == linked)
        #expect(model.activeJob != nil)
        #expect(WorktreeScope.resolve(model.settings.repositoryPath)?.kind == .linkedWorktree)
        #expect(box.recent.map(\.path) == [linked, cli.repository.resolvingSymlinksInPath().path])
        #expect(box.defaults.string(forKey: "xq.repositoryPath") == linked)
        #expect(cli.calls().allSatisfy { $0 == ["status", "--json"] || $0 == ["logs", "job-1", "--tail", "200"] })
        #expect(cli.cwds().last.map { URL(fileURLWithPath: $0).resolvingSymlinksInPath().path } == linked)
        #expect(try FileManager.default.contentsOfDirectory(atPath: linked) == [".git"])
    }

    enum CLIChoice: CaseIterable { case custom, missing, legacy, override }

    @Test(arguments: CLIChoice.allCases)
    func switchingKeepsExecutablePreferencesAndFallbackNotices(choice: CLIChoice) async throws {
        let box = try RepositorySandbox(); defer { box.cleanUp() }
        try box.cli.setStatus("idle")
        let next = try box.folder("Another project")
        let home = try box.folder("Home")
        var environment = ["HOME": home]
        let saved: String
        switch choice {
        case .custom: saved = box.cli.executable.path
        case .missing: saved = home + "/missing xq"
        case .legacy:
            saved = try box.folder("Home/.local/bin") + "/xq"
            try FileManager.default.copyItem(atPath: box.cli.executable.path, toPath: saved)
        case .override:
            saved = home + "/previous xq"
            environment["XQ_CLI_PATH"] = box.cli.executable.path
        }
        box.defaults.set(saved, forKey: "xq.cliPath")
        if choice != .legacy { box.defaults.set(true, forKey: "xq.cliPathChosen") }
        box.defaults.set(box.cli.repository.path, forKey: "xq.repositoryPath")
        func resolve() -> GUISettings {
            GUISettings.resolve(arguments: [], environment: environment, defaults: box.defaults, bundled: box.cli.executable)
        }
        var expected = resolve()
        #expect((expected.cliNotice != nil) == (choice == .missing || choice == .legacy))
        #expect((expected.previousCLIPath != nil) == (choice == .legacy))
        let model = QueueViewModel(settings: expected)
        try model.openRepository(at: next, defaults: box.defaults)
        try await waitForRead(model)
        expected.repositoryPath = next
        #expect(model.settings == expected && resolve() == expected)
        #expect(box.defaults.string(forKey: "xq.cliPath") == saved)
        #expect(box.defaults.bool(forKey: "xq.cliPathChosen") == (choice != .legacy))
    }

    @Test func switchingCannotBypassAnActiveConfirmationOrCleanupSheet() async throws {
        let box = try RepositorySandbox(); defer { box.cleanUp() }
        let other = try box.folder("Another project")
        try box.cli.setStatus("active")
        let model = box.cli.viewModel()
        await model.refresh()
        await model.cancel(try #require(model.activeJob))
        let pending = try #require(model.pendingConfirmation)
        #expect(!model.canSwitchRepository)
        try model.openRepository(at: other, defaults: box.defaults)
        #expect(model.pendingConfirmation == pending && model.settings == box.cli.settings)
        model.dismissConfirmation()
        #expect(model.canSwitchRepository)

        try box.cli.setStatus("idle") { $0["paused"] = true }
        try box.cli.write(#"{"schema_version":1,"applied":false,"estimated_bytes":0,"entries":[]}"#, as: "clean-preview.json")
        await model.refresh()
        await model.previewCleanup()
        let cleanup = model.cleanup
        guard case .preview = cleanup else { Issue.record("Expected a cleanup preview"); return }
        #expect(!model.canSwitchRepository)
        try model.openRepository(at: other, defaults: box.defaults)
        #expect(model.cleanup == cleanup && model.settings == box.cli.settings)
        #expect(box.defaults.persistentDomain(forName: box.domain)?.isEmpty != false)
        model.dismissCleanup()
        #expect(model.canSwitchRepository)
    }

    @Test func switchingCannotInterruptAnActionInFlight() async throws {
        let box = try RepositorySandbox(); defer { box.cleanUp() }
        let other = try box.folder("Another project")
        let runner = try ActionProbe(status: box.cli.fixture("idle"))
        let model = QueueViewModel(settings: box.cli.settings, runner: { runner })
        await model.refresh()
        var checked = false
        runner.onPause = {
            #expect(model.actionInFlight && !model.canSwitchRepository)
            try model.openRepository(at: other, defaults: box.defaults)
            checked = true
        }
        await model.pause()
        runner.onPause = nil
        #expect(checked && model.canSwitchRepository)
        #expect(model.settings == box.cli.settings)
        #expect(box.defaults.persistentDomain(forName: box.domain)?.isEmpty != false)
    }

    @Test(.enabled(if: ProcessInfo.processInfo.environment["XQ_BIN"] != nil, "set XQ_BIN to a built xq binary"))
    func realUnregisteredWorktreesStayUnregisteredOnSwitch() async throws {
        let box = try RepositorySandbox(); defer { box.cleanUp() }
        let runner = try PrivateHomeRunner(home: box.folder("Private home"))
        let main = box.cli.repository
        let linked = box.cli.directory.appendingPathComponent("Task checkout", isDirectory: true)
        func git(_ arguments: String...) async throws {
            let result = try await runner.run(executable: URL(fileURLWithPath: "/usr/bin/git"),
                                              arguments: arguments, workingDirectory: main, timeout: 15)
            try #require(result.exitCode == 0, "\(result.stderrString)")
        }
        try await git("init", "-q", "-b", "main")
        try await git("-c", "user.email=t@example.com", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "init")
        try await git("worktree", "add", "-q", "-b", "task", linked.path)
        let binary = try #require(ProcessInfo.processInfo.environment["XQ_BIN"])
        let model = QueueViewModel(settings: GUISettings(cliPath: binary), runner: { runner })
        for folder in [main, linked, main] {
            try model.openRepository(at: folder.path, defaults: box.defaults)
            try await waitForRead(model, expecting: .needsSetup(.noBuilder))
            #expect(model.settings.repositoryPath == folder.resolvingSymlinksInPath().path)
            #expect(try FileManager.default.contentsOfDirectory(atPath: folder.path) == [".git"])
            #expect(!FileManager.default.fileExists(atPath: runner.home + "/.local"))
        }
        #expect(box.recent.map(\.path) == [main, linked].map { $0.resolvingSymlinksInPath().path })
    }

    private func waitForRead(_ model: QueueViewModel, expecting screen: QueueScreen = .queue) async throws {
        let deadline = ContinuousClock.now + .seconds(10)
        while (model.screen == .reading || model.isRefreshing) && ContinuousClock.now < deadline {
            try await Task.sleep(for: .milliseconds(5))
        }
        #expect(model.screen == screen && !model.isRefreshing)
    }
}
