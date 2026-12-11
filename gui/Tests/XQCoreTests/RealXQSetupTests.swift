import Foundation
import Testing
@testable import XQCore

/// Drives the real `xq` binary from the setup model, inside a temporary home
/// and temporary Git worktrees. Set `XQ_BIN` to a built binary
/// (`go build -o /tmp/xq ./cmd/xq`); without it these tests are skipped.
private let realXQ: String? = ProcessInfo.processInfo.environment["XQ_BIN"]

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
        try "#!/bin/sh\nHOME='\(home.path)' XDG_STATE_HOME= XDG_DATA_HOME= exec '\(xq)' \"$@\"\n"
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
    private func model(_ repo: RealRepo, worktree: URL) -> SetupViewModel {
        SetupViewModel(
            settings: GUISettings(cliPath: repo.wrapper.path, repositoryPath: worktree.path),
            locator: ExecutableLocator(environment: [:], home: repo.home.path) { _ in false })
    }

    @Test func installsIdempotentlyIntoTheSelectedLinkedWorktreeOnly() async throws {
        let repo = try RealRepo(xq: realXQ!); defer { repo.cleanUp() }
        let setup = model(repo, worktree: repo.linked)
        #expect(setup.scope?.kind == .linkedWorktree)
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
        await setup.setUpQueue()
        #expect(setup.queueSetupError == nil, "\(setup.queueSetupError ?? "")")
        #expect(setup.registration == .registered(.dedicated))
        #expect(!repo.exists(".claude", in: repo.main), "queue setup is separate from agent installation")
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
