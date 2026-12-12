import Foundation
import Testing
@testable import XQCore

/// Temporary home, PATH directories and worktree for detection and install tests.
private struct Sandbox {
    let root: URL
    var home: URL { root.appendingPathComponent("home", isDirectory: true) }
    var bin: URL { root.appendingPathComponent("path bin", isDirectory: true) }

    init() throws {
        root = FileManager.default.temporaryDirectory.appendingPathComponent("xq setup \(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: home, withIntermediateDirectories: true)
        try FileManager.default.createDirectory(at: bin, withIntermediateDirectories: true)
    }
    func cleanUp() { try? FileManager.default.removeItem(at: root) }

    @discardableResult
    func makeExecutable(_ name: String, in directory: URL, script: String = "#!/bin/sh\nexit 0\n") throws -> URL {
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        let url = directory.appendingPathComponent(name)
        try script.write(to: url, atomically: true, encoding: .utf8)
        try FileManager.default.setAttributes([.posixPermissions: 0o755], ofItemAtPath: url.path)
        return url
    }

    func locator(path: String?) -> ExecutableLocator {
        ExecutableLocator(environment: path.map { ["PATH": $0] } ?? [:], home: home.path) { p in
            // Keep system directories out of the result so the tests are
            // independent of what is installed on the host.
            guard p.hasPrefix(root.path) else { return false }
            return ExecutableLocator.fileIsExecutable(p)
        }
    }
}

@MainActor
@Suite struct SetupTests {
    private func worktreeCLI() throws -> FakeCLI {
        let cli = try FakeCLI()
        try FileManager.default.createDirectory(at: cli.repository.appendingPathComponent(".git"), withIntermediateDirectories: true)
        return cli
    }

    // MARK: Detection

    @Test func detectsClientsOnPathWithoutRunningThem() throws {
        let box = try Sandbox(); defer { box.cleanUp() }
        let marker = box.root.appendingPathComponent("ran")
        try box.makeExecutable("claude", in: box.bin, script: "#!/bin/sh\ntouch '\(marker.path)'\n")
        try box.makeExecutable("codex", in: box.bin)
        let found = box.locator(path: "relative/bin:\(box.bin.path)").detectClients()
        #expect(found.map(\.client) == [.claude, .codex])
        #expect(found.allSatisfy { $0.source == .path })
        #expect(found[0].path == box.bin.appendingPathComponent("claude").path)
        #expect(!FileManager.default.fileExists(atPath: marker.path), "detection must never execute a candidate")
    }

    @Test func detectsConventionalHomeLocationsWithEmptyPath() throws {
        let box = try Sandbox(); defer { box.cleanUp() }
        try box.makeExecutable("opencode", in: box.home.appendingPathComponent(".opencode/bin"))
        try box.makeExecutable("claude", in: box.home.appendingPathComponent(".claude/local"))
        let found = box.locator(path: nil).detectClients()
        #expect(found.map(\.client) == [.claude, .opencode])
        #expect(found.allSatisfy { $0.source == .conventional })
    }

    @Test func detectionIsEmptyWithoutExecutables() throws {
        let box = try Sandbox(); defer { box.cleanUp() }
        // A non-executable file and a directory with a client's name are not clients.
        try "x".write(to: box.bin.appendingPathComponent("codex"), atomically: true, encoding: .utf8)
        try FileManager.default.createDirectory(at: box.bin.appendingPathComponent("claude"), withIntermediateDirectories: false)
        #expect(box.locator(path: box.bin.path).detectClients().isEmpty)
    }

    @Test func pathEntryWinsOverConventionalAndXQIsFoundToo() throws {
        let box = try Sandbox(); defer { box.cleanUp() }
        try box.makeExecutable("claude", in: box.bin)
        try box.makeExecutable("claude", in: box.home.appendingPathComponent(".local/bin"))
        try box.makeExecutable("xq", in: box.home.appendingPathComponent(".local/bin"))
        let locator = box.locator(path: box.bin.path)
        #expect(locator.detectClients().first?.path == box.bin.appendingPathComponent("claude").path)
        #expect(locator.findXQ()?.path == box.home.appendingPathComponent(".local/bin/xq").path)
    }

    @Test func detectionSuggestsButManualSelectionStillInstalls() async throws {
        let box = try Sandbox(); defer { box.cleanUp() }
        let cli = try worktreeCLI(); defer { cli.cleanUp() }
        try box.makeExecutable("codex", in: box.bin)
        let setup = SetupViewModel(settings: cli.settings, locator: box.locator(path: box.bin.path))
        #expect(setup.selectedClients == [.codex], "detected clients are pre-selected")
        #expect(setup.detection(for: .claude) == nil)
        setup.selectedClients.insert(.claude)   // manual choice, not detected
        setup.selectedClients.remove(.codex)
        await setup.installSelected()
        #expect(cli.calls() == [["install", "claude", "--global"]])

        let empty = SetupViewModel(settings: cli.settings, locator: try Sandbox().locator(path: nil))
        #expect(empty.detected.isEmpty && empty.selectedClients.isEmpty)
        empty.selectedClients = [.opencode]
        await empty.installSelected()
        #expect(cli.calls().last == ["install", "opencode", "--global"])
    }

    // MARK: Install through the CLI client

    @Test func installsEachSelectedClientAsOneArgvInTheWorktree() async throws {
        let cli = try worktreeCLI(); defer { cli.cleanUp() }
        let setup = SetupViewModel(settings: cli.settings, locator: try Sandbox().locator(path: nil))
        setup.agentScope = .worktree
        setup.selectedClients = [.opencode, .claude, .codex]
        await setup.installSelected()
        #expect(cli.calls() == [["install", "claude"], ["install", "codex"], ["install", "opencode"]])
        let expected = cli.repository.resolvingSymlinksInPath().path
        #expect(cli.cwds().count == 3 && cli.cwds().allSatisfy { URL(fileURLWithPath: $0).resolvingSymlinksInPath().path == expected })
        #expect(!cli.calls().contains { $0.contains("all") }, "the GUI never installs `all`, which would mix results")
    }

    @Test func conflictKeepsPartialOutputAndOtherClientsStillInstall() async throws {
        let cli = try worktreeCLI(); defer { cli.cleanUp() }
        try cli.write("""
            Unchanged .claude/hooks/xcodequeue-pre-command.sh
            Resolve the reported issues and rerun installation before following the trust steps.

            claude: Trust the project hooks.

            """, as: "install-claude.out")
        try cli.write("""
            xq install: conflict at ".claude/skills/xcodequeue/SKILL.md": existing file has different content
            Move .claude/skills/xcodequeue/SKILL.md to a backup path, then rerun xq install.

            """, as: "install-claude.err")
        try cli.write("1", as: "install-claude.code")
        try cli.write("Installed .codex/hooks.json\n\ncodex: Trust the project, then use /hooks.\n", as: "install-codex.out")
        let setup = SetupViewModel(settings: cli.settings, locator: try Sandbox().locator(path: nil))
        setup.selectedClients = [.claude, .codex]
        await setup.installSelected()

        let claude = try #require(setup.outcomes[.claude])
        #expect(claude.state == .conflict && claude.exitCode == 1)
        #expect(claude.unchanged == [".claude/hooks/xcodequeue-pre-command.sh"], "partial stdout is preserved")
        #expect(claude.conflicts == [.init(
            path: ".claude/skills/xcodequeue/SKILL.md", reason: "existing file has different content",
            resolution: "Move .claude/skills/xcodequeue/SKILL.md to a backup path, then rerun xq install.")])
        #expect(claude.trustDeferred && claude.trustSteps == ["claude: Trust the project hooks."])
        #expect(claude.stdout.contains("Resolve the reported issues"))
        #expect(claude.stderr.contains("conflict at"))

        let codex = try #require(setup.outcomes[.codex])
        #expect(codex.isSuccess && codex.changed == [".codex/hooks.json"])
        #expect(codex.trustSteps == ["codex: Trust the project, then use /hooks."])

        // The conflicted client can be re-run alone once the user resolves it.
        try FileManager.default.removeItem(at: cli.directory.appendingPathComponent("install-claude.err"))
        try FileManager.default.removeItem(at: cli.directory.appendingPathComponent("install-claude.code"))
        await setup.install(.claude)
        #expect(setup.outcomes[.claude]?.isSuccess == true)
        #expect(setup.outcomes[.codex]?.isSuccess == true)
    }

    @Test func plainFailureAndUnrunnableCLIAreReportedPerClient() async throws {
        let cli = try worktreeCLI(); defer { cli.cleanUp() }
        try cli.write("xq install: not a git worktree\n", as: "fail-install-codex")
        let setup = SetupViewModel(settings: cli.settings, locator: try Sandbox().locator(path: nil))
        setup.selectedClients = [.claude, .codex]
        await setup.installSelected()
        #expect(setup.outcomes[.claude]?.isSuccess == true)
        #expect(setup.outcomes[.codex]?.state == .failed)
        #expect(setup.outcomes[.codex]?.stderr == "xq install: not a git worktree\n")

        setup.useCustomCLI(cli.directory.appendingPathComponent("missing").path)
        await setup.install(.claude)
        guard case .notRun? = setup.outcomes[.claude]?.state else { Issue.record("expected notRun"); return }
    }

    @Test func parsesChangedUnchangedTrustAndTemplate() {
        let out = """
            Installed .claude/settings.json
            Unchanged .claude/skills/xcodequeue/SKILL.md

            claude: Review the hooks.

            Optional template to add to your repository instructions

            ## Project builds and runs

            Use the skill.
            """
        let outcome = InstallOutcome.parse(client: .claude, exitCode: 0, stdout: out, stderr: "")
        #expect(outcome.changed == [".claude/settings.json"])
        #expect(outcome.unchanged == [".claude/skills/xcodequeue/SKILL.md"])
        #expect(outcome.trustSteps == ["claude: Review the hooks."])
        #expect(outcome.repositoryInstructions == "## Project builds and runs\n\nUse the skill.")
        #expect(outcome.isSuccess && !outcome.changedNothing)
    }

    // MARK: Queue setup is separate and explicit

    @Test func queueSetupRunsInitOnlyOnRequestAndReportsRegistration() async throws {
        let cli = try worktreeCLI(); defer { cli.cleanUp() }
        try cli.write("builder is not registered. Run xq init in this repository\n", as: "fail-status")
        let setup = SetupViewModel(settings: cli.settings, locator: try Sandbox().locator(path: nil))
        setup.installTerminalCommand = false
        #expect(setup.registration == .unknown)
        await setup.checkQueue()
        #expect(setup.registration == .unregistered)
        #expect(cli.calls() == [["status", "--json"]], "checking is read-only")

        try cli.setStatus("idle", as: "after-init.json")
        await setup.confirm()
        #expect(cli.calls().contains(["init"]))
        #expect(!cli.calls().contains { $0.first == "install" }, "queue setup never installs agents")
        #expect(setup.queueSetupMessage == "Registered dedicated builder")
        guard case .registered = setup.registration else { Issue.record("\(setup.registration)"); return }

        setup.builderChoice = .mainWorktree
        await setup.confirm()
        #expect(!setup.canConfirm && setup.builderRefusal != nil)
        #expect(!cli.calls().contains(["init", "--use-main-worktree"]))
    }

    @Test func queueSetupFailureIsShown() async throws {
        let cli = try worktreeCLI(); defer { cli.cleanUp() }
        try cli.write("xq init: not a repository\n", as: "fail-init")
        try cli.write("builder is not registered. Run xq init in this repository\n", as: "fail-status")
        let setup = SetupViewModel(settings: cli.settings, locator: try Sandbox().locator(path: nil))
        setup.installTerminalCommand = false
        await setup.checkQueue()
        await setup.confirm()
        #expect(setup.queueSetupError?.contains("not a repository") == true)
    }

    // MARK: Paging never acts

    @Test func pageNavigationNeverRunsTheCLI() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        let setup = SetupViewModel(settings: cli.settings, locator: try Sandbox().locator(path: nil))
        #expect(setup.page == .choose && !setup.canGoBack)
        setup.goForward(); #expect(setup.page == .review && setup.isLastPage)
        setup.goForward(); #expect(setup.page == .review, "no page past the last")
        setup.goBack(); setup.goBack()
        #expect(setup.page == .choose)
        setup.go(to: .review)
        for direction in [-1.0, 1.0, -1.0, 1.0] {
            setup.handleScroll(.init(fingerDeltaX: 120 * direction, phase: .began))
            setup.handleScroll(.init(fingerDeltaX: 0, phase: .ended))
        }
        await Task.yield()
        #expect(cli.calls().isEmpty, "paging by button, dot or swipe runs nothing")
        #expect(setup.outcomes.isEmpty && setup.registration == .unknown)
    }

    @Test func swipeMovesPagesInBothDirections() {
        let setup = SetupViewModel(settings: GUISettings(cliPath: "/x", repositoryPath: "/y"), locator: ExecutableLocator(environment: [:], home: "/nonexistent"))
        #expect(setup.handleScroll(.init(fingerDeltaX: -100, phase: .began)))   // fingers left -> next
        #expect(setup.page == .review)
        _ = setup.handleScroll(.init(fingerDeltaX: 0, phase: .ended))
        _ = setup.handleScroll(.init(fingerDeltaX: 100, phase: .began))          // fingers right -> back
        #expect(setup.page == .choose)
    }

    // MARK: Swipe recognizer

    @Test func recognizerFiresOncePerGestureAndIgnoresMomentum() {
        var r = SwipeRecognizer()
        #expect(r.handle(.init(fingerDeltaX: -30, phase: .began)).direction == nil)
        #expect(r.handle(.init(fingerDeltaX: -30, phase: .changed)).direction == nil)
        #expect(r.handle(.init(fingerDeltaX: -30, phase: .changed)).direction == .forward)
        #expect(r.handle(.init(fingerDeltaX: -50, phase: .changed)) == (nil, true), "rest of the gesture is swallowed, no repeat")
        #expect(r.handle(.init(fingerDeltaX: -50, phase: .changed, isMomentum: true)) == (nil, true))
        _ = r.handle(.init(fingerDeltaX: 0, phase: .ended))
        #expect(r.handle(.init(fingerDeltaX: 120, phase: .began)).direction == .backward)
    }

    @Test func recognizerIgnoresVerticalAndDiagonalScrolling() {
        var r = SwipeRecognizer()
        #expect(r.handle(.init(fingerDeltaX: 5, deltaY: -200, phase: .began)) == (nil, false))
        #expect(r.handle(.init(fingerDeltaX: -90, deltaY: -300, phase: .changed)) == (nil, false))
        _ = r.handle(.init(fingerDeltaX: 0, phase: .ended))
        // An almost-horizontal drift with some vertical movement still counts.
        #expect(r.handle(.init(fingerDeltaX: -100, deltaY: 20, phase: .began)).direction == .forward)
    }

    @Test func recognizerLeavesEditableTextAndSidewaysScrollingAlone() {
        var r = SwipeRecognizer()
        #expect(r.handle(.init(fingerDeltaX: -200, phase: .began, overEditableText: true)) == (nil, false))
        _ = r.handle(.init(fingerDeltaX: 0, phase: .ended))
        #expect(r.handle(.init(fingerDeltaX: 200, phase: .began, overHorizontallyScrollableContent: true)) == (nil, false))
        // Drifting off the log mid-gesture does not suddenly turn the page.
        _ = r.handle(.init(fingerDeltaX: 0, phase: .ended))
        #expect(r.handle(.init(fingerDeltaX: -10, phase: .began, overHorizontallyScrollableContent: true)) == (nil, false))
        #expect(r.handle(.init(fingerDeltaX: -200, phase: .changed)) == (nil, false))
        _ = r.handle(.init(fingerDeltaX: 0, phase: .ended))
        #expect(r.handle(.init(fingerDeltaX: -200, phase: .began)).direction == .forward)
    }

    @Test func recognizerHandlesPhaselessWheelsWithAnIdleReset() {
        var r = SwipeRecognizer()
        #expect(r.handle(.init(fingerDeltaX: -50, phase: .none, timestamp: 1.0)).direction == nil)
        #expect(r.handle(.init(fingerDeltaX: -50, phase: .none, timestamp: 1.05)).direction == .forward)
        #expect(r.handle(.init(fingerDeltaX: -50, phase: .none, timestamp: 1.1)).direction == nil)
        #expect(r.handle(.init(fingerDeltaX: 100, phase: .none, timestamp: 2.0)).direction == .backward)
    }

    // MARK: First run

    @Test func firstRunOnlyForAnUnconfiguredFirstLaunch() {
        func defaults() -> UserDefaults { UserDefaults(suiteName: "xq-onboarding-\(UUID().uuidString)")! }
        let empty = GUISettings()
        #expect(OnboardingPreference.shouldPresentFirstRun(settings: empty, arguments: [], environment: [:], defaults: defaults()))
        // A configured fixture launch (environment or arguments) is never interrupted.
        #expect(!OnboardingPreference.shouldPresentFirstRun(
            settings: GUISettings(cliPath: "/f/xq"), arguments: [], environment: ["XQ_CLI_PATH": "/f/xq"], defaults: defaults()))
        #expect(!OnboardingPreference.shouldPresentFirstRun(
            settings: empty, arguments: ["app", "--repo", "/r"], environment: [:], defaults: defaults()))
        #expect(!OnboardingPreference.shouldPresentFirstRun(
            settings: GUISettings(cliPath: "/xq", repositoryPath: "/r"), arguments: [], environment: [:], defaults: defaults()))
        // A running job always wins.
        #expect(!OnboardingPreference.shouldPresentFirstRun(settings: empty, arguments: [], environment: [:], defaults: defaults(), hasActiveJob: true))
        // Skipping remembers only a preference, and writes nothing else.
        let d = defaults()
        OnboardingPreference.markDismissed(defaults: d)
        #expect(!OnboardingPreference.shouldPresentFirstRun(settings: empty, arguments: [], environment: [:], defaults: d))
    }

    @Test func openingAndSkippingSetupRunsNothing() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        let setup = SetupViewModel(settings: cli.settings, locator: try Sandbox().locator(path: nil))
        setup.goForward(); setup.goForward()
        setup.refreshTerminalStatus()
        setup.redetectClients()
        await Task.yield()
        #expect(cli.calls().isEmpty)
    }

    // MARK: Worktree scope

    @Test func scopeDistinguishesMainLinkedAndSubfolders() throws {
        let box = try Sandbox(); defer { box.cleanUp() }
        let main = box.root.appendingPathComponent("main")
        try FileManager.default.createDirectory(at: main.appendingPathComponent(".git"), withIntermediateDirectories: true)
        let linked = box.root.appendingPathComponent("linked")
        try FileManager.default.createDirectory(at: linked.appendingPathComponent("Sources/App"), withIntermediateDirectories: true)
        try "gitdir: /elsewhere".write(to: linked.appendingPathComponent(".git"), atomically: true, encoding: .utf8)

        let mainScope = try #require(WorktreeScope.resolve(main.path))
        #expect(mainScope.kind == .mainWorktree && !mainScope.isSubfolder)
        let linkedScope = try #require(WorktreeScope.resolve(linked.appendingPathComponent("Sources/App").path))
        #expect(linkedScope.kind == .linkedWorktree && linkedScope.isSubfolder)
        #expect(linkedScope.root == linked.standardizedFileURL.path)
        #expect(WorktreeScope.resolve("") == nil)
        #expect(WorktreeScope.resolve(box.home.path) == nil)
    }
}
