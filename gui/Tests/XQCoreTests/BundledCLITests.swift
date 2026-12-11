import Foundation
import Testing
@testable import XQCore

private struct Scratch {
    let root: URL
    init() throws {
        root = FileManager.default.temporaryDirectory.appendingPathComponent("xq bundled \(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: root, withIntermediateDirectories: true)
    }
    func cleanUp() { try? FileManager.default.removeItem(at: root) }

    @discardableResult
    func executable(_ relative: String) throws -> URL {
        let url = root.appendingPathComponent(relative)
        try FileManager.default.createDirectory(at: url.deletingLastPathComponent(), withIntermediateDirectories: true)
        try "#!/bin/sh\nexit 0\n".write(to: url, atomically: true, encoding: .utf8)
        try FileManager.default.setAttributes([.posixPermissions: 0o755], ofItemAtPath: url.path)
        return url
    }

    func defaults() -> UserDefaults { UserDefaults(suiteName: "xq-test-\(UUID().uuidString)")! }
}

@Suite struct BundledCLITests {
    @Test func locatesTheHelperRelativeToWhereverTheAppIs() throws {
        let box = try Scratch(); defer { box.cleanUp() }
        try box.executable("First/XcodeQueue.app/Contents/Helpers/xq")
        let first = box.root.appendingPathComponent("First/XcodeQueue.app")
        #expect(BundledCLI.locate(bundleURL: first)?.path == first.appendingPathComponent("Contents/Helpers/xq").path)

        // Moving the app to another folder (or renaming it) changes the result with it.
        let moved = box.root.appendingPathComponent("Elsewhere/Renamed App.app")
        try FileManager.default.createDirectory(at: moved.deletingLastPathComponent(), withIntermediateDirectories: true)
        try FileManager.default.moveItem(at: first, to: moved)
        #expect(BundledCLI.locate(bundleURL: first) == nil)
        #expect(BundledCLI.locate(bundleURL: moved)?.path == moved.appendingPathComponent("Contents/Helpers/xq").path)
    }

    @Test func aBareExecutableOrNonExecutableHelperIsNotBundled() throws {
        let box = try Scratch(); defer { box.cleanUp() }
        #expect(BundledCLI.locate(bundleURL: box.root) == nil)
        let helper = box.root.appendingPathComponent("A.app/Contents/Helpers/xq")
        try FileManager.default.createDirectory(at: helper.deletingLastPathComponent(), withIntermediateDirectories: true)
        try "x".write(to: helper, atomically: true, encoding: .utf8)
        #expect(BundledCLI.locate(bundleURL: box.root.appendingPathComponent("A.app")) == nil)
    }

    @Test func homeFollowsTheHOMEVariableLikeXQDoes() {
        #expect(UserHome.path(environment: ["HOME": "/disposable/home"]) == "/disposable/home")
        #expect(UserHome.path(environment: ["HOME": "relative"]) == FileManager.default.homeDirectoryForCurrentUser.path)
        #expect(UserHome.path(environment: [:]) == FileManager.default.homeDirectoryForCurrentUser.path)
    }

    // MARK: Which xq the GUI runs

    @Test func bundledIsTheDefaultWhenNothingWasChosen() throws {
        let box = try Scratch(); defer { box.cleanUp() }
        let bundled = try box.executable("App.app/Contents/Helpers/xq")
        let settings = GUISettings.resolve(arguments: [], environment: [:], defaults: box.defaults(), bundled: bundled)
        #expect(settings.cliPath == bundled.path && settings.cliSource == .bundled && settings.cliNotice == nil)
        #expect(!settings.isComplete, "still needs a repository")
    }

    @Test func launchOverridesBeatSavedAndBundled() throws {
        let box = try Scratch(); defer { box.cleanUp() }
        let bundled = try box.executable("App.app/Contents/Helpers/xq")
        let saved = try box.executable("saved/xq")
        let defaults = box.defaults()
        defaults.set(saved.path, forKey: "xq.cliPath")
        defaults.set("/saved/repo", forKey: "xq.repositoryPath")

        let fromEnv = GUISettings.resolve(
            arguments: [], environment: ["XQ_CLI_PATH": "/env/xq", "XQ_REPOSITORY": "/env/repo"],
            defaults: defaults, bundled: bundled)
        #expect(fromEnv == GUISettings(cliPath: "/env/xq", repositoryPath: "/env/repo", cliSource: .launchOverride))
        let fromArgs = GUISettings.resolve(
            arguments: ["app", "--xq-path", "/arg/xq", "--repo", "/arg/repo"],
            environment: ["XQ_CLI_PATH": "/env/xq"], defaults: defaults, bundled: bundled)
        #expect(fromArgs == GUISettings(cliPath: "/arg/xq", repositoryPath: "/arg/repo", cliSource: .launchOverride))
        // An explicitly chosen custom executable that still exists is respected over the bundled one.
        let fromSaved = GUISettings.resolve(arguments: [], environment: [:], defaults: defaults, bundled: bundled)
        #expect(fromSaved == GUISettings(cliPath: saved.path, repositoryPath: "/saved/repo", cliSource: .custom))
    }

    @Test func aSavedPathThatDisappearedFallsBackToBundledAndSaysSo() throws {
        let box = try Scratch(); defer { box.cleanUp() }
        let bundled = try box.executable("App.app/Contents/Helpers/xq")
        let old = try box.executable("temporary/xq")
        let defaults = box.defaults()
        defaults.set(old.path, forKey: "xq.cliPath")
        defaults.set("/repo", forKey: "xq.repositoryPath")
        try FileManager.default.removeItem(at: old)

        var settings = GUISettings.resolve(arguments: [], environment: [:], defaults: defaults, bundled: bundled)
        #expect(settings.cliPath == bundled.path && settings.cliSource == .bundled)
        #expect(settings.isComplete, "the repository is still remembered")
        #expect(settings.cliNotice?.contains(old.path) == true && settings.cliNotice?.contains("bundled") == true)
        #expect(defaults.string(forKey: "xq.cliPath") == old.path, "resolving never rewrites preferences")

        // If the path comes back it is used again; saving the fallback forgets it.
        _ = try box.executable("temporary/xq")
        #expect(GUISettings.resolve(arguments: [], environment: [:], defaults: defaults, bundled: bundled).cliSource == .custom)
        try FileManager.default.removeItem(at: old)
        settings.save(to: defaults)
        #expect(defaults.string(forKey: "xq.cliPath") == nil)
        let again = GUISettings.resolve(arguments: [], environment: [:], defaults: defaults, bundled: bundled)
        #expect(again.cliSource == .bundled && again.cliNotice == nil)
    }

    @Test func aStaleCustomPathWithNoBundleFindsNothingInsteadOfFailingSilently() throws {
        let box = try Scratch(); defer { box.cleanUp() }
        let defaults = box.defaults()
        defaults.set("/gone/xq", forKey: "xq.cliPath")
        let settings = GUISettings.resolve(arguments: [], environment: [:], defaults: defaults, bundled: nil)
        #expect(settings.cliNotice != nil)
        #expect(settings.cliSource == .none || settings.cliSource == .conventional)
    }

    @Test func onlyAnExplicitCustomPathIsEverSaved() throws {
        let box = try Scratch(); defer { box.cleanUp() }
        let bundled = try box.executable("App.app/Contents/Helpers/xq")
        let custom = try box.executable("mine/xq")
        let defaults = box.defaults()

        var settings = GUISettings.defaultCLI(repositoryPath: "/r", bundled: bundled)
        settings.save(to: defaults)
        #expect(defaults.string(forKey: "xq.cliPath") == nil, "the bundled path follows the app and is never saved")
        #expect(defaults.string(forKey: "xq.repositoryPath") == "/r")

        settings.useCustomCLI(custom.path, bundled: bundled)
        settings.save(to: defaults)
        #expect(defaults.string(forKey: "xq.cliPath") == custom.path)
        settings.useDefaultCLI(bundled: bundled)
        #expect(settings.cliSource == .bundled && settings.cliPath == bundled.path)
        settings.save(to: defaults)
        #expect(defaults.string(forKey: "xq.cliPath") == nil)

        // A launch override is not persisted and does not erase an earlier choice.
        defaults.set(custom.path, forKey: "xq.cliPath")
        GUISettings(cliPath: "/override/xq", repositoryPath: "/r", cliSource: .launchOverride).save(to: defaults)
        #expect(defaults.string(forKey: "xq.cliPath") == custom.path)
    }

    // MARK: Upgrading from versions that saved whatever xq they found

    @Test func anAutomaticallySavedConventionalPathGivesWayToBundledWithADeliberateSwitch() throws {
        let box = try Scratch(); defer { box.cleanUp() }
        let bundled = try box.executable("App.app/Contents/Helpers/xq")
        let environment = ["HOME": box.root.appendingPathComponent("home").path]
        let legacy = try box.executable("home/.local/bin/xq")   // what an earlier version found and saved
        let defaults = box.defaults()
        defaults.set(legacy.path, forKey: "xq.cliPath")         // no explicit-choice mark: written by the old save()
        defaults.set("/repo", forKey: "xq.repositoryPath")

        var settings = GUISettings.resolve(arguments: [], environment: environment, defaults: defaults, bundled: bundled)
        #expect(settings.cliSource == .bundled && settings.cliPath == bundled.path, "the upgraded app runs its own xq")
        #expect(settings.previousCLIPath == legacy.path)
        #expect(settings.cliNotice?.contains(legacy.path) == true && settings.cliNotice?.contains("bundled") == true)

        // Saving without a decision keeps the switch available on the next launch.
        settings.save(to: defaults)
        #expect(defaults.string(forKey: "xq.cliPath") == legacy.path && !defaults.bool(forKey: "xq.cliPathChosen"))
        #expect(GUISettings.resolve(arguments: [], environment: environment, defaults: defaults, bundled: bundled)
            .previousCLIPath == legacy.path)

        // Switching back is deliberate and then sticks as a real custom choice.
        settings.useCustomCLI(legacy.path, bundled: bundled)
        #expect(settings.previousCLIPath == nil && settings.cliNotice == nil)
        settings.save(to: defaults)
        #expect(defaults.bool(forKey: "xq.cliPathChosen"))
        let chosen = GUISettings.resolve(arguments: [], environment: environment, defaults: defaults, bundled: bundled)
        #expect(chosen.cliSource == .custom && chosen.cliPath == legacy.path && chosen.cliNotice == nil)

        // Keeping the bundled copy forgets the old path for good.
        var keep = chosen
        keep.useDefaultCLI(bundled: bundled)
        keep.save(to: defaults)
        #expect(defaults.string(forKey: "xq.cliPath") == nil && !defaults.bool(forKey: "xq.cliPathChosen"))
        let after = GUISettings.resolve(arguments: [], environment: environment, defaults: defaults, bundled: bundled)
        #expect(after.cliSource == .bundled && after.previousCLIPath == nil && after.cliNotice == nil)
    }

    @Test func realExplicitOverridesFromEarlierVersionsAreKept() throws {
        let box = try Scratch(); defer { box.cleanUp() }
        let bundled = try box.executable("App.app/Contents/Helpers/xq")
        let environment = ["HOME": box.root.appendingPathComponent("home").path]
        // A path outside the locations earlier versions searched was picked by hand.
        let picked = try box.executable("dev/build/xq")
        let defaults = box.defaults()
        defaults.set(picked.path, forKey: "xq.cliPath")
        let settings = GUISettings.resolve(arguments: [], environment: environment, defaults: defaults, bundled: bundled)
        #expect(settings.cliSource == .custom && settings.cliPath == picked.path && settings.previousCLIPath == nil)

        // A conventional location chosen explicitly in this version is kept too.
        let conventional = try box.executable("home/.local/bin/xq")
        var chosen = settings
        chosen.useCustomCLI(conventional.path, bundled: bundled)
        chosen.save(to: defaults)
        let again = GUISettings.resolve(arguments: [], environment: environment, defaults: defaults, bundled: bundled)
        #expect(again.cliSource == .custom && again.cliPath == conventional.path && again.cliNotice == nil)

        // Without a bundled copy (development), the old behaviour is unchanged.
        defaults.removeObject(forKey: "xq.cliPathChosen")
        let bare = GUISettings.resolve(arguments: [], environment: environment, defaults: defaults, bundled: nil)
        #expect(bare.cliSource == .custom && bare.cliPath == conventional.path)
    }

    @Test func freshLaunchWithTheBundledCopyStillOffersFirstRun() throws {
        let box = try Scratch(); defer { box.cleanUp() }
        let bundled = try box.executable("App.app/Contents/Helpers/xq")
        let defaults = box.defaults()
        let settings = GUISettings.resolve(arguments: [], environment: [:], defaults: defaults, bundled: bundled)
        #expect(OnboardingPreference.shouldPresentFirstRun(
            settings: settings, arguments: [], environment: [:], defaults: defaults))
    }
}
