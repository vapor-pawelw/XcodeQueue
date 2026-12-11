import Foundation
import Testing
@testable import XQCore

/// A disposable HOME, a stand-in "packaged xq", and helpers to inspect it. Nothing
/// here touches the real home folder, PATH or shell files.
private struct Home {
    let root: URL
    var home: URL { root.appendingPathComponent("home dir", isDirectory: true) }
    var source: URL { root.appendingPathComponent("Fake.app/Contents/Helpers/xq") }
    var command: URL { home.appendingPathComponent(".local/bin/xq") }

    init(sourceBody: String = "#!/bin/sh\necho 'fake xq v1'\n") throws {
        root = FileManager.default.temporaryDirectory.appendingPathComponent("xq term \(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: home, withIntermediateDirectories: true)
        try setSource(sourceBody)
    }

    func cleanUp() { try? FileManager.default.removeItem(at: root) }

    func setSource(_ body: String) throws {
        try FileManager.default.createDirectory(at: source.deletingLastPathComponent(), withIntermediateDirectories: true)
        try body.write(to: source, atomically: true, encoding: .utf8)
        try FileManager.default.setAttributes([.posixPermissions: 0o755], ofItemAtPath: source.path)
    }

    func installer(shell: ShellKind = .zsh, environment: [String: String] = [:]) -> TerminalCommandInstaller {
        TerminalCommandInstaller(
            home: home, source: source, shell: shell, environment: environment, extraSearchDirectories: [])
    }

    func read(_ relative: String) -> String? { try? String(contentsOf: home.appendingPathComponent(relative), encoding: .utf8) }
    func write(_ text: String, _ relative: String) throws {
        let url = home.appendingPathComponent(relative)
        try FileManager.default.createDirectory(at: url.deletingLastPathComponent(), withIntermediateDirectories: true)
        try text.write(to: url, atomically: true, encoding: .utf8)
    }

    /// Every file and directory under home, relative, for "nothing else changed".
    func tree() -> [String] {
        let base = home.path + "/"
        let items = FileManager.default.enumerator(atPath: home.path)?.allObjects as? [String] ?? []
        return items.sorted().map { $0.hasPrefix(base) ? String($0.dropFirst(base.count)) : $0 }
    }

    /// Starts a real shell the way Terminal or an agent would, with this HOME, no
    /// `xq` anywhere on PATH and nothing inherited from the real environment.
    func shell(_ path: String, _ flags: [String], _ script: String) throws -> String {
        let process = Process()
        process.executableURL = URL(fileURLWithPath: path)
        process.arguments = flags + ["-c", script]
        process.environment = ["HOME": home.path, "PATH": "/usr/bin:/bin:/usr/sbin:/sbin", "TERM": "dumb"]
        process.currentDirectoryURL = root
        let out = Pipe()
        process.standardOutput = out
        process.standardError = FileHandle.nullDevice
        process.standardInput = FileHandle.nullDevice
        try process.run()
        let data = out.fileHandleForReading.readDataToEndOfFile()
        process.waitUntilExit()
        return String(decoding: data, as: UTF8.self).trimmingCharacters(in: .whitespacesAndNewlines)
    }
}

@Suite struct TerminalCommandTests {
    // MARK: Fresh install

    @Test func installsAStandaloneCopyAndConfiguresZshOnce() async throws {
        let h = try Home(); defer { h.cleanUp() }
        let installer = h.installer()
        #expect(installer.inspect().command == .notInstalled)
        let plan = installer.plan()
        #expect(plan.actions == ["Copy xq to ~/.local/bin/xq", "Add ~/.local/bin to PATH in ~/.zshenv (new Terminal windows)"])

        let outcome = await installer.apply()
        #expect(outcome.isSuccess && outcome.errors.isEmpty, "\(outcome)")
        #expect(outcome.status.isCurrent && outcome.status.command == .current)
        #expect(try Data(contentsOf: h.command) == Data(contentsOf: h.source), "an exact standalone copy")
        let mode = try FileManager.default.attributesOfItem(atPath: h.command.path)[.posixPermissions] as? Int
        #expect(mode == 0o755)
        #expect(h.tree() == [".local", ".local/bin", ".local/bin/xq", ".local/share", ".local/share/xcodequeue",
                             ".local/share/xcodequeue/terminal-command.json", ".zshenv"],
                "only the command, its ownership record and one startup file")
        let zshenv = try #require(h.read(".zshenv"))
        #expect(zshenv.components(separatedBy: TerminalCommandInstaller.startMarker).count == 2)
        #expect(zshenv.contains(".local/bin"))
    }

    @Test func aNewLoginAndInteractiveZshAndBashResolveTheSameCommand() async throws {
        let h = try Home(); defer { h.cleanUp() }
        #expect(try h.shell("/bin/zsh", ["-l"], "command -v xq").isEmpty, "no xq before setup")
        _ = await h.installer(shell: .zsh).apply()
        let expected = h.command.resolvingSymlinksInPath().path
        for flags in [["-l"], ["-i"], []] {
            let found = try h.shell("/bin/zsh", flags, "command -v xq")
            #expect(URL(fileURLWithPath: found).resolvingSymlinksInPath().path == expected, "zsh \(flags): \(found)")
        }
        #expect(try h.shell("/bin/zsh", ["-l"], "xq") == "fake xq v1", "the installed copy runs")

        let b = try Home(); defer { b.cleanUp() }
        _ = await b.installer(shell: .bash).apply()
        #expect(b.read(".bash_profile")?.contains(TerminalCommandInstaller.startMarker) == true)
        let found = try b.shell("/bin/bash", ["-l"], "command -v xq")
        #expect(URL(fileURLWithPath: found).resolvingSymlinksInPath().path == b.command.resolvingSymlinksInPath().path, "\(found)")
    }

    // MARK: Idempotence and preserved content

    @Test func repeatingSetupChangesNothing() async throws {
        let h = try Home(); defer { h.cleanUp() }
        try h.write("export EDITOR=vim\n# my notes", ".zshenv")   // no trailing newline
        let installer = h.installer()
        _ = await installer.apply()
        let afterFirst = try #require(h.read(".zshenv"))
        #expect(afterFirst.hasPrefix("export EDITOR=vim\n# my notes\n"), "user content is untouched and kept first")
        let record = try Data(contentsOf: h.home.appendingPathComponent(".local/share/xcodequeue/terminal-command.json"))
        let commandBytes = try Data(contentsOf: h.command)

        for _ in 0..<2 {
            let again = await installer.apply()
            #expect(again.isSuccess && again.changed.isEmpty, "\(again)")
            #expect(h.read(".zshenv") == afterFirst, "no duplicate PATH edit")
        }
        #expect(try Data(contentsOf: h.command) == commandBytes)
        #expect(try Data(contentsOf: h.home.appendingPathComponent(".local/share/xcodequeue/terminal-command.json")) == record)
        #expect(installer.plan().isEmpty)
    }

    @Test func anExistingPathSettingForTheFolderIsRespectedInAnyZshFile() async throws {
        let h = try Home(); defer { h.cleanUp() }
        try h.write("# PATH=$HOME/.local/bin:$PATH\nalias x=y\n", ".zshenv")   // only a comment
        try h.write("export PATH=\"$HOME/.local/bin:$PATH\"\n", ".zshrc")
        let outcome = await h.installer().apply()
        #expect(outcome.isSuccess)
        #expect(outcome.status.path == .configured(file: h.home.appendingPathComponent(".zshrc").path))
        #expect(h.read(".zshenv") == "# PATH=$HOME/.local/bin:$PATH\nalias x=y\n", "no edit when the user already handles PATH")
        #expect(outcome.unchanged.contains { $0.contains(".zshrc") })
    }

    @Test func zdotdirAndBashStartupFileChoiceFollowTheShellsOwnRules() async throws {
        let h = try Home(); defer { h.cleanUp() }
        let custom = h.home.appendingPathComponent("config/zsh")
        _ = await h.installer(environment: ["ZDOTDIR": custom.path]).apply()
        #expect(h.read("config/zsh/.zshenv")?.contains(TerminalCommandInstaller.startMarker) == true)
        #expect(h.read(".zshenv") == nil)

        // bash reads only the first of .bash_profile, .bash_login, .profile.
        let b = try Home(); defer { b.cleanUp() }
        try b.write("# login\n", ".profile")
        _ = await b.installer(shell: .bash).apply()
        #expect(b.read(".profile")?.contains(TerminalCommandInstaller.startMarker) == true)
        #expect(b.read(".bash_profile") == nil, "creating .bash_profile would hide the user's .profile")
        #expect(try b.shell("/bin/bash", ["-l"], "command -v xq").hasSuffix(".local/bin/xq"))
    }

    // MARK: Unsupported shell, conflicts and ownership

    @Test func anUnsupportedShellGetsTheCommandButNoStartupFileEdits() async throws {
        let h = try Home(); defer { h.cleanUp() }
        #expect(ShellKind.detect(shellPath: "/opt/homebrew/bin/fish") == .unsupported("fish"))
        let installer = h.installer(shell: .unsupported("fish"))
        #expect(installer.plan().notes.contains { $0.contains("fish") })
        let outcome = await installer.apply()
        #expect(outcome.isSuccess && outcome.status.command == .current)
        #expect(outcome.status.path == .unsupportedShell("fish"))
        #expect(outcome.warnings.contains { $0.contains("fish") && $0.contains("PATH") })
        #expect(!h.tree().contains { $0.hasPrefix(".config") || $0 == ".zshenv" || $0.contains("profile") })
    }

    @Test func aDifferentExistingXQIsNeverReplacedAndPathIsLeftAlone() async throws {
        let h = try Home(); defer { h.cleanUp() }
        let theirs = "#!/bin/sh\necho theirs\n"
        try h.write(theirs, ".local/bin/xq")
        try FileManager.default.setAttributes([.posixPermissions: 0o755], ofItemAtPath: h.command.path)
        let installer = h.installer()
        guard case .conflict = installer.inspect().command else { Issue.record("expected conflict"); return }
        #expect(installer.plan().isEmpty && installer.plan().notes.first?.contains("different program") == true)

        for _ in 0..<2 {
            let outcome = await installer.apply()
            #expect(!outcome.isSuccess && outcome.conflict != nil && outcome.changed.isEmpty)
        }
        #expect(h.read(".local/bin/xq") == theirs, "custom executable preserved")
        #expect(h.read(".zshenv") == nil, "PATH is not pointed at a program XcodeQueue does not own")
        #expect(!installer.inspect().canRepair)
    }

    @Test func symlinksAndDirectoriesAtTheLocationAreConflicts() async throws {
        let h = try Home(); defer { h.cleanUp() }
        try FileManager.default.createDirectory(at: h.command.deletingLastPathComponent(), withIntermediateDirectories: true)
        try FileManager.default.createSymbolicLink(at: h.command, withDestinationURL: h.source)   // even to an identical file
        let outcome = await h.installer().apply()
        #expect(outcome.conflict?.contains("symbolic link") == true)
        #expect((try? FileManager.default.destinationOfSymbolicLink(atPath: h.command.path)) == h.source.path)

        let d = try Home(); defer { d.cleanUp() }
        try FileManager.default.createDirectory(at: d.command, withIntermediateDirectories: true)
        #expect(await d.installer().apply().conflict?.contains("not a regular file") == true)
    }

    @Test func anIdenticalCopyIsAdoptedAndAHandEditedOneBecomesAConflict() async throws {
        let h = try Home(); defer { h.cleanUp() }
        try FileManager.default.createDirectory(at: h.command.deletingLastPathComponent(), withIntermediateDirectories: true)
        try FileManager.default.copyItem(at: h.source, to: h.command)
        let installer = h.installer()
        #expect(installer.inspect().command == .current)
        #expect(await installer.apply().isSuccess)

        // Later edited by the user: no longer ours, so a new app version does not overwrite it.
        try h.setSource("#!/bin/sh\necho 'fake xq v2'\n")
        #expect(installer.inspect().command == .outdated, "an unedited copy of ours is just old")
        try "#!/bin/sh\necho mine\n".write(to: h.command, atomically: true, encoding: .utf8)
        guard case .conflict = installer.inspect().command else { Issue.record("expected conflict"); return }
        #expect(await installer.apply().conflict != nil)
        #expect(h.read(".local/bin/xq") == "#!/bin/sh\necho mine\n")
    }

    // MARK: Disappearance, refresh, restore

    @Test func aDeletedCommandIsReportedAndRestoredOnlyOnRequest() async throws {
        let h = try Home(); defer { h.cleanUp() }
        let installer = h.installer()
        #expect(!installer.inspect().needsRestore, "never installed means nothing to restore")
        _ = await installer.apply()
        try FileManager.default.removeItem(at: h.command)

        let status = installer.inspect()
        #expect(status.command == .missing && status.needsRestore && status.canRepair)
        #expect(installer.inspect() == status, "inspecting writes nothing")
        #expect(!FileManager.default.fileExists(atPath: h.command.path))

        let restored = await installer.apply()
        #expect(restored.isSuccess && restored.changed.contains { $0.contains("~/.local/bin/xq") })
        #expect(restored.changed.count == 1, "the PATH setting was still there")
        #expect(installer.inspect().isCurrent)
    }

    @Test func restoreAlsoRepairsAMissingPathSettingAndRefreshesAnOlderCopy() async throws {
        let h = try Home(); defer { h.cleanUp() }
        let installer = h.installer()
        _ = await installer.apply()
        try "".write(to: h.home.appendingPathComponent(".zshenv"), atomically: true, encoding: .utf8)
        var status = installer.inspect()
        #expect(status.command == .current && status.needsRestore, "PATH setting removed")
        #expect((await installer.apply()).changed.count == 1)
        #expect(installer.inspect().isCurrent)

        try h.setSource("#!/bin/sh\necho 'fake xq v2'\n")
        status = installer.inspect()
        #expect(status.command == .outdated && status.needsRestore)
        #expect(installer.plan().actions == ["Update xq at ~/.local/bin/xq to the version in this app"])
        let refreshed = await installer.apply()
        #expect(refreshed.changed == ["Updated ~/.local/bin/xq"])
        #expect(try h.shell("/bin/zsh", ["-l"], "xq") == "fake xq v2")
        #expect(h.read(".zshenv")?.components(separatedBy: TerminalCommandInstaller.startMarker).count == 2)
    }

    @Test func theInstalledCopyIsIndependentOfTheApp() async throws {
        let h = try Home(); defer { h.cleanUp() }
        _ = await h.installer().apply()
        try FileManager.default.removeItem(at: h.root.appendingPathComponent("Fake.app"))   // app moved or deleted
        #expect(try h.shell("/bin/zsh", ["-l"], "xq") == "fake xq v1")
        #expect(h.installer().inspect().command == .current, "nothing newer to offer, nothing to repair")
    }

    @Test func aCopyThatCannotStartIsNotLeftBehind() async throws {
        let h = try Home(sourceBody: "#!/bin/sh\nexit 3\n"); defer { h.cleanUp() }
        let outcome = await h.installer().apply()
        #expect(!outcome.isSuccess && outcome.errors.first?.contains("status 3") == true)
        #expect(!FileManager.default.fileExists(atPath: h.command.path))
        #expect(h.read(".zshenv") == nil, "PATH is not edited for a command that does not run")
    }

    @Test func withoutAPackagedCopyNothingIsWritten() async throws {
        let h = try Home(); defer { h.cleanUp() }
        let installer = TerminalCommandInstaller(home: h.home, source: nil, shell: .zsh, environment: [:], extraSearchDirectories: [])
        #expect(installer.inspect().command == .sourceUnavailable && !installer.inspect().canRepair)
        let outcome = await installer.apply()
        #expect(!outcome.isSuccess && h.tree().isEmpty)
    }

    @Test func anotherXQElsewhereIsReportedButNotTouched() async throws {
        let h = try Home(); defer { h.cleanUp() }
        let other = h.root.appendingPathComponent("brew/bin")
        try FileManager.default.createDirectory(at: other, withIntermediateDirectories: true)
        try FileManager.default.copyItem(at: h.source, to: other.appendingPathComponent("xq"))
        let installer = TerminalCommandInstaller(
            home: h.home, source: h.source, shell: .zsh, environment: ["PATH": "relative:\(other.path)"],
            extraSearchDirectories: [])
        #expect(installer.plan().notes.contains { $0.contains(other.path) })
        let outcome = await installer.apply()
        #expect(outcome.isSuccess && outcome.warnings.contains { $0.contains(other.path) })
        #expect(FileManager.default.fileExists(atPath: other.appendingPathComponent("xq").path))
    }
}
