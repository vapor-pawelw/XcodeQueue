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

    /// A disposable prefix (like Homebrew's or /usr/local) holding an older xq.
    func stalePrefix() throws -> URL {
        let bin = root.appendingPathComponent("prefix/bin", isDirectory: true)
        try FileManager.default.createDirectory(at: bin, withIntermediateDirectories: true)
        let stale = bin.appendingPathComponent("xq")
        try "#!/bin/sh\necho 'stale xq'\n".write(to: stale, atomically: true, encoding: .utf8)
        try FileManager.default.setAttributes([.posixPermissions: 0o755], ofItemAtPath: stale.path)
        return bin
    }

    func blocks(_ relative: String) -> Int {
        (read(relative)?.components(separatedBy: TerminalCommandInstaller.startMarker).count ?? 1) - 1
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
        #expect(plan.actions == ["Copy xq to ~/.local/bin/xq",
                                 "Put ~/.local/bin first on PATH in ~/.zshenv and ~/.zprofile (new Terminal windows and agent hooks)"])

        let outcome = await installer.apply()
        #expect(outcome.isSuccess && outcome.errors.isEmpty, "\(outcome)")
        #expect(outcome.status.isCurrent && outcome.status.command == .current)
        #expect(try Data(contentsOf: h.command) == Data(contentsOf: h.source), "an exact standalone copy")
        let mode = try FileManager.default.attributesOfItem(atPath: h.command.path)[.posixPermissions] as? Int
        #expect(mode == 0o755)
        #expect(h.tree() == [".local", ".local/bin", ".local/bin/xq", ".local/share", ".local/share/xcodequeue",
                             ".local/share/xcodequeue/terminal-command.json", ".zprofile", ".zshenv"],
                "only the command, its ownership record and the two startup files zsh reads")
        #expect(h.blocks(".zshenv") == 1 && h.blocks(".zprofile") == 1)
        #expect(h.read(".zshenv")?.contains(".local/bin") == true)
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
        let outcome = await b.installer(shell: .bash).apply()
        #expect(outcome.isSuccess, "\(outcome)")
        #expect(b.blocks(".bash_profile") == 1 && b.blocks(".bashrc") == 1)
        for flags in [["-l"], ["-l", "-i"], ["-i"]] {
            let found = try b.shell("/bin/bash", flags, "command -v xq")
            #expect(URL(fileURLWithPath: found).resolvingSymlinksInPath().path == b.command.resolvingSymlinksInPath().path, "bash \(flags): \(found)")
        }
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

        let profile = try #require(h.read(".zprofile"))
        for _ in 0..<2 {
            let again = await installer.apply()
            #expect(again.isSuccess && again.changed.isEmpty, "\(again)")
            #expect(h.read(".zshenv") == afterFirst && h.read(".zprofile") == profile, "no duplicate PATH edit")
        }
        #expect(try Data(contentsOf: h.command) == commandBytes)
        #expect(try Data(contentsOf: h.home.appendingPathComponent(".local/share/xcodequeue/terminal-command.json")) == record)
        #expect(installer.plan().isEmpty)
    }

    @Test func existingUserPathSettingsAreKeptAndTheManagedBlockStillCoversEveryZsh() async throws {
        // A .zshrc line reaches only interactive shells, so agent hooks would miss xq.
        let h = try Home(); defer { h.cleanUp() }
        try h.write("# PATH=$HOME/.local/bin:$PATH\nalias x=y\n", ".zshenv")
        let zshrc = "export PATH=\"$HOME/.local/bin:$PATH\"\n"
        try h.write(zshrc, ".zshrc")
        let outcome = await h.installer().apply()
        #expect(outcome.isSuccess, "\(outcome)")
        #expect(h.read(".zshenv")?.hasPrefix("# PATH=$HOME/.local/bin:$PATH\nalias x=y\n\n") == true, "user lines kept first")
        #expect(h.read(".zshrc") == zshrc, "files zsh does not need for this are not edited")
        #expect(try h.shell("/bin/zsh", [], "command -v xq").hasSuffix(".local/bin/xq"))
    }

    // MARK: PATH order (path_helper, Homebrew) and effective files

    @Test func zshLoginShellsKeepTheCommandFirstAfterPathHelperAndHomebrewStyleReordering() async throws {
        let h = try Home(); defer { h.cleanUp() }
        let prefix = try h.stalePrefix()
        // Like `brew shellenv` in .zprofile, and a prefix prepended in .zshenv.
        try h.write("export PATH=\"\(prefix.path):$PATH\"\n", ".zshenv")
        try h.write("export PATH=\"\(prefix.path):$PATH\"\n", ".zprofile")
        #expect(try h.shell("/bin/zsh", ["-l"], "xq") == "stale xq", "the stale copy wins before setup")

        let outcome = await h.installer().apply()
        #expect(outcome.isSuccess && outcome.status.isCurrent && outcome.status.startupIssue == nil, "\(outcome)")
        for flags in [["-l"], ["-l", "-i"], ["-i"], []] {
            #expect(try h.shell("/bin/zsh", flags, "xq") == "fake xq v1", "zsh \(flags)")
        }
        // /etc/zprofile runs path_helper after .zshenv, which moves /usr/local/bin and
        // /etc/paths.d entries (Homebrew) ahead; the .zprofile block runs after it.
        let loginPath = try h.shell("/bin/zsh", ["-l"], "print -r -- $PATH")
        #expect(loginPath.hasPrefix(h.home.appendingPathComponent(".local/bin").path + ":"), "\(loginPath)")
        #expect(loginPath.components(separatedBy: ":").filter { $0.hasSuffix(".local/bin") }.count == 1, "no duplicates")
    }

    @Test func aLaterUserSettingThatReordersPathIsReportedAndRemembered() async throws {
        let h = try Home(); defer { h.cleanUp() }
        let prefix = try h.stalePrefix()
        let line = "export PATH=\"\(prefix.path):$PATH\"\n"
        try h.write(line, ".zshrc")   // runs after the managed blocks in interactive shells
        let outcome = await h.installer().apply()
        let issue = try #require(outcome.status.startupIssue, "\(outcome)")
        #expect(issue.contains("Terminal windows") && issue.contains(prefix.appendingPathComponent("xq").path))
        #expect(!outcome.isSuccess && outcome.conflict == issue && !outcome.status.isCurrent)
        #expect(h.read(".zshrc") == line, "the user's setting is reported, not changed")

        // Any later look at the status, in a new installer, still reports it ...
        let status = h.installer().inspect()
        #expect(status.startupIssue == issue && !status.summary.hasPrefix("Set up"))
        #expect(!status.canRepair && !status.needsRestore, "XcodeQueue cannot fix the user's setting itself")
        // ... until the startup files change.
        try h.write("# moved\n", ".zshrc")
        #expect(h.installer().inspect().startupIssue == nil && h.installer().inspect().isCurrent)
        #expect(await h.installer().apply().isSuccess)
    }

    @Test func bashWithAPathLineOnlyInBashrcIsSetUpForLoginAndInteractiveShells() async throws {
        let h = try Home(); defer { h.cleanUp() }
        let prefix = try h.stalePrefix()
        let bashrc = "export PATH=\"$HOME/.local/bin:$PATH\"\nexport PATH=\"\(prefix.path):$PATH\"\nalias ll='ls -l'"
        try h.write(bashrc, ".bashrc")   // no login file: Terminal's login bash never reads this
        let installer = h.installer(shell: .bash)
        #expect(installer.inspect().path == .notConfigured(files: [
            h.home.appendingPathComponent(".bash_profile").path, h.home.appendingPathComponent(".bashrc").path]))

        let outcome = await installer.apply()
        #expect(outcome.isSuccess && outcome.status.isCurrent, "\(outcome)")
        #expect(h.read(".bashrc")?.hasPrefix(bashrc + "\n\n") == true, "user content kept and first")
        #expect(h.blocks(".bashrc") == 1 && h.blocks(".bash_profile") == 1)
        for flags in [["-l"], ["-l", "-i"], ["-i"]] {
            #expect(try h.shell("/bin/bash", flags, "xq") == "fake xq v1", "bash \(flags)")
        }
        #expect(await installer.apply().changed.isEmpty, "idempotent")
    }

    @Test func anOlderManagedBlockIsReplacedBetweenItsMarkersOnly() async throws {
        let h = try Home(); defer { h.cleanUp() }
        let old = "before\n\(TerminalCommandInstaller.startMarker)\nexport PATH=\"$HOME/.local/bin:$PATH\"\n\(TerminalCommandInstaller.endMarker)\nafter\n"
        try h.write(old, ".zprofile")
        try FileManager.default.setAttributes([.posixPermissions: 0o600], ofItemAtPath: h.home.appendingPathComponent(".zprofile").path)
        #expect(await h.installer().apply().isSuccess)
        let new = try #require(h.read(".zprofile"))
        #expect(new.hasPrefix("before\n\(TerminalCommandInstaller.startMarker)\n") && new.hasSuffix("\(TerminalCommandInstaller.endMarker)\nafter\n"))
        #expect(!new.contains("export PATH=\"$HOME/.local/bin:$PATH\""))
        #expect(h.blocks(".zprofile") == 1)
        let mode = try FileManager.default.attributesOfItem(atPath: h.home.appendingPathComponent(".zprofile").path)[.posixPermissions] as? Int
        #expect(mode == 0o600, "permissions kept")

        // A block whose end marker was deleted is not guessed at.
        let b = try Home(); defer { b.cleanUp() }
        let broken = "\(TerminalCommandInstaller.startMarker)\nsomething\n"
        try b.write(broken, ".zshenv")
        let outcome = await b.installer().apply()
        #expect(outcome.conflict?.contains("incomplete") == true && b.read(".zshenv") == broken)
        guard case .blocked = b.installer().inspect().path else { Issue.record("expected blocked"); return }
    }

    @Test func startupSymlinksAreFollowedOnlyToTheUsersOwnRegularFile() async throws {
        let h = try Home(); defer { h.cleanUp() }
        // A dotfiles-style link: the edit goes to the target and the link stays.
        let dotfiles = h.root.appendingPathComponent("dotfiles/zshenv")
        try FileManager.default.createDirectory(at: dotfiles.deletingLastPathComponent(), withIntermediateDirectories: true)
        try "export A=1\n".write(to: dotfiles, atomically: true, encoding: .utf8)
        try FileManager.default.createSymbolicLink(at: h.home.appendingPathComponent(".zshenv"), withDestinationURL: dotfiles)
        // A broken link is preserved exactly and reported.
        let missing = h.root.appendingPathComponent("dotfiles/zprofile-gone")
        try FileManager.default.createSymbolicLink(at: h.home.appendingPathComponent(".zprofile"), withDestinationURL: missing)

        let installer = h.installer()
        guard case .blocked(_, let reason) = installer.inspect().path else { Issue.record("expected blocked"); return }
        #expect(reason.contains("~/.zprofile") && reason.contains("does not exist"))
        #expect(installer.plan().notes.contains { $0.contains("~/.zprofile") })
        let outcome = await installer.apply()
        #expect(!outcome.isSuccess && outcome.conflict == reason, "\(outcome)")
        #expect(try FileManager.default.destinationOfSymbolicLink(atPath: h.home.appendingPathComponent(".zprofile").path) == missing.path)
        #expect(!FileManager.default.fileExists(atPath: missing.path), "nothing created through the broken link")
        #expect(try FileManager.default.destinationOfSymbolicLink(atPath: h.home.appendingPathComponent(".zshenv").path) == dotfiles.path)
        let edited = try String(contentsOf: dotfiles, encoding: .utf8)
        #expect(edited.hasPrefix("export A=1\n\n") && edited.contains(TerminalCommandInstaller.startMarker))

        // A link to a directory is not followed either.
        let d = try Home(); defer { d.cleanUp() }
        try FileManager.default.createSymbolicLink(at: d.home.appendingPathComponent(".zprofile"), withDestinationURL: d.root)
        guard case .blocked(_, let dirReason) = d.installer().inspect().path else { Issue.record("expected blocked"); return }
        #expect(dirReason.contains("not a regular file"))
    }

    @Test func zshenvThatMovesZDOTDIRSendsTheLoginBlockThere() async throws {
        let h = try Home(); defer { h.cleanUp() }
        let zshenv = "export ZDOTDIR=\"$HOME/.config/zsh\"\ntouch \"$HOME/SIDE_EFFECT\"\n"
        try h.write(zshenv, ".zshenv")
        let marker = h.home.appendingPathComponent("SIDE_EFFECT")
        let profile = h.home.appendingPathComponent(".config/zsh/.zprofile").path

        // Before setup the folder is not known without running .zshenv, so it
        // is described, not guessed as ~/.zprofile.
        #expect(h.installer().plan().actions.contains {
            $0.contains("the .zprofile in the ZDOTDIR that ~/.zshenv sets") && !$0.contains("~/.zprofile")
        })
        #expect(!FileManager.default.fileExists(atPath: marker.path), "planning ran .zshenv")

        let outcome = await h.installer().apply()   // the explicit action may run it
        #expect(outcome.isSuccess, "\(outcome)")
        #expect(h.blocks(".zshenv") == 1 && h.blocks(".config/zsh/.zprofile") == 1)
        #expect(h.read(".zprofile") == nil, "zsh would not read it")
        #expect(try h.shell("/bin/zsh", ["-l"], "xq") == "fake xq v1")

        // Later inspections, as after a relaunch, use what setup found and run nothing.
        try FileManager.default.removeItem(at: marker)
        let status = h.installer().inspect()
        #expect(status.isCurrent && status.needsRestore == false, "\(status)")
        guard case .configured(let files) = status.path else { Issue.record("\(status.path)"); return }
        #expect(files.contains(profile))
        #expect(h.installer().plan().isEmpty)
        #expect(!FileManager.default.fileExists(atPath: marker.path), "inspecting ran .zshenv")

        // A changed .zshenv may point elsewhere: no longer claimed as verified
        // until the explicit action asks zsh again.
        try h.write(h.read(".zshenv")!.replacingOccurrences(of: ".config/zsh", with: ".zsh2"), ".zshenv")
        let changed = h.installer().inspect()
        #expect(changed.path == .notConfigured(files: ["the .zprofile in the ZDOTDIR that ~/.zshenv sets"]))
        #expect(!FileManager.default.fileExists(atPath: marker.path))
        let again = await h.installer().apply()
        #expect(again.isSuccess && again.status.isCurrent, "\(again)")
        #expect(h.blocks(".zsh2/.zprofile") == 1 && h.blocks(".zshenv") == 1)
    }

    /// Inspection and planning run at launch and on refresh, on the main actor.
    /// A `.zshenv` that only mentions ZDOTDIR must never be run by them.
    @MainActor @Test func inspectingAndPlanningNeverRunTheUsersZshenv() async throws {
        let h = try Home(); defer { h.cleanUp() }
        try h.write("# ZDOTDIR is not set here\ntouch \"$HOME/SIDE_EFFECT\"\nsleep 30\n", ".zshenv")
        let before = h.tree()
        let started = Date()
        let installer = h.installer()
        let status = installer.inspect()
        _ = installer.plan()
        _ = installer.plan(for: status)
        let model = TerminalCommandModel(installer: installer)
        model.refresh()
        #expect(Date().timeIntervalSince(started) < 5, "blocked on a shell")
        #expect(h.tree() == before, "nothing written and .zshenv not run")
        #expect(!FileManager.default.fileExists(atPath: h.home.appendingPathComponent("SIDE_EFFECT").path))
        #expect(status.path == .notConfigured(files: [
            h.home.appendingPathComponent(".zshenv").path, "the .zprofile in the ZDOTDIR that ~/.zshenv sets"]))
    }

    @Test func zdotdirAndBashStartupFileChoiceFollowTheShellsOwnRules() async throws {
        let h = try Home(); defer { h.cleanUp() }
        let custom = h.home.appendingPathComponent("config/zsh")
        _ = await h.installer(environment: ["ZDOTDIR": custom.path]).apply()
        #expect(h.blocks("config/zsh/.zshenv") == 1 && h.blocks("config/zsh/.zprofile") == 1)
        #expect(h.read(".zshenv") == nil && h.read(".zprofile") == nil)

        // bash reads only the first of .bash_profile, .bash_login, .profile.
        let b = try Home(); defer { b.cleanUp() }
        try b.write("# login\n", ".profile")
        _ = await b.installer(shell: .bash).apply()
        #expect(b.blocks(".profile") == 1 && b.blocks(".bashrc") == 1)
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
        #expect(!h.tree().contains { $0.hasPrefix(".config") || $0.hasPrefix(".zsh") || $0.contains("profile") || $0 == ".bashrc" })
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
        #expect(h.read(".zshenv") == nil && h.read(".zprofile") == nil, "PATH is not pointed at a program XcodeQueue does not own")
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
        #expect(h.blocks(".zshenv") == 1 && h.blocks(".zprofile") == 1)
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
        #expect(h.tree() == [".local", ".local/bin"], "no command, no temporary file, no ownership record, no PATH edit")
        let status = h.installer().inspect()
        #expect(status.command == .notInstalled && !status.wasInstalled && !status.needsRestore,
                "a failed first install is not later offered as a restore")
    }

    @Test func aNewVersionThatCannotStartLeavesTheWorkingCopyAndRecord() async throws {
        let h = try Home(); defer { h.cleanUp() }
        #expect(await h.installer().apply().isSuccess)
        let record = try Data(contentsOf: h.home.appendingPathComponent(".local/share/xcodequeue/terminal-command.json"))
        try h.setSource("#!/bin/sh\nexit 4\n")
        let outcome = await h.installer().apply()
        #expect(outcome.errors.first?.contains("status 4") == true)
        #expect(h.read(".local/bin/xq") == "#!/bin/sh\necho 'fake xq v1'\n", "the old copy still works")
        #expect(try Data(contentsOf: h.home.appendingPathComponent(".local/share/xcodequeue/terminal-command.json")) == record)
        #expect(h.installer().inspect().command == .outdated)
        #expect(try FileManager.default.contentsOfDirectory(atPath: h.command.deletingLastPathComponent().path) == ["xq"])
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
        #expect(outcome.isSuccess && outcome.unchanged.contains { $0.contains(other.path) && $0.contains("first") })
        #expect(FileManager.default.fileExists(atPath: other.appendingPathComponent("xq").path))
    }
}
