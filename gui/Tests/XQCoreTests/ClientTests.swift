import Foundation
import Testing
@testable import XQCore

@Suite struct ClientTests {
    @Test func commandArgumentArrays() {
        #expect(XQCommand.status.arguments == ["status", "--json"])
        #expect(XQCommand.jobStatus("job-1").arguments == ["status", "job-1", "--json"])
        #expect(XQCommand.logs("job-1", tail: 50).arguments == ["logs", "job-1", "--tail", "50"])
        #expect(XQCommand.cancel("job-1").arguments == ["cancel", "job-1"])
        #expect(XQCommand.pause(abort: false).arguments == ["pause"])
        #expect(XQCommand.pause(abort: true).arguments == ["pause", "--abort"])
        #expect(XQCommand.resume.arguments == ["resume"])
        #expect(XQCommand.cleanPreview.arguments == ["clean", "--json"])
        #expect(XQCommand.cleanApply.arguments == ["clean", "--apply", "--json"])
    }

    /// Arguments reach the CLI untouched: no shell expansion, splitting or
    /// substitution, even with metacharacters, and the executable and working
    /// directory paths contain spaces.
    @Test func argumentsArePassedDirectlyWithoutAShell() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        try cli.setStatus("active")
        try cli.write("line\n", as: "logs.txt")
        let hostile = "job; touch pwned $(touch pwned2) `touch pwned3` *"
        _ = try await cli.client().logs(hostile, tail: 7)
        try await cli.client().cancel(hostile)

        #expect(cli.calls() == [["logs", hostile, "--tail", "7"], ["cancel", hostile]])
        for name in ["pwned", "pwned2", "pwned3"] {
            #expect(!FileManager.default.fileExists(atPath: cli.repository.appendingPathComponent(name).path))
            #expect(!FileManager.default.fileExists(atPath: cli.directory.appendingPathComponent(name).path))
        }
        let expected = cli.repository.resolvingSymlinksInPath().path
        #expect(cli.cwds().allSatisfy { URL(fileURLWithPath: $0).resolvingSymlinksInPath().path == expected })
    }

    @Test func jobIDsThatLookLikeFlagsAreRefused() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        await #expect(throws: XQError.invalidJobID("--all")) { try await cli.client().cancel("--all") }
        #expect(cli.calls().isEmpty)
    }

    @Test func missingExecutableGivesDiagnostic() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        let client = XQClient(executable: cli.directory.appendingPathComponent("nope"), repository: cli.repository)
        await #expect(throws: XQError.executableUnavailable(path: cli.directory.appendingPathComponent("nope").path)) {
            _ = try await client.queueStatus()
        }
    }

    @Test func missingRepositoryGivesDiagnosticWithoutLaunching() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        let gone = cli.directory.appendingPathComponent("gone")
        let client = XQClient(executable: cli.executable, repository: gone)
        await #expect(throws: XQError.repositoryUnavailable(path: gone.path)) { _ = try await client.queueStatus() }
        #expect(cli.calls().isEmpty)
    }

    @Test func cliFailureCarriesStderr() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        try cli.write("repository is not registered; run xq init\n", as: "fail-status")
        await #expect(throws: XQError.commandFailed(
            command: "status", exitCode: 1, stderr: "repository is not registered; run xq init")) {
            _ = try await cli.client().queueStatus()
        }
    }

    @Test func unsupportedSchemaVersion() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        try cli.setStatus("idle") { $0["schema_version"] = 2; $0["jobs"] = "reshaped" }
        await #expect(throws: XQError.unsupportedSchema(found: 2)) { _ = try await cli.client().queueStatus() }
    }

    @Test func garbageOutputIsMalformedNotACrash() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        try cli.write("not json", as: "status.json")
        do { _ = try await cli.client().queueStatus(); Issue.record("expected failure") }
        catch let error as XQError { guard case .malformedOutput = error else { Issue.record("\(error)"); return } }
    }

    @Test func runnerTimesOutAndBoundsOutput() async throws {
        let runner = ProcessCommandRunner(captureLimit: 16)
        let slow = try await runner.run(
            executable: URL(fileURLWithPath: "/bin/sleep"), arguments: ["5"],
            workingDirectory: FileManager.default.temporaryDirectory, timeout: 0.3)
        #expect(slow.timedOut)
        let big = try await runner.run(
            executable: URL(fileURLWithPath: "/usr/bin/yes"), arguments: ["--help"],
            workingDirectory: FileManager.default.temporaryDirectory, timeout: 0.3)
        #expect(big.stdout.count <= 16)
    }

    @Test func settingsPrecedence() {
        let defaults = UserDefaults(suiteName: "xq-test-\(UUID().uuidString)")!
        defaults.set("/saved/xq", forKey: "xq.cliPath")
        defaults.set("/saved/repo", forKey: "xq.repositoryPath")
        let fromEnv = GUISettings.resolve(
            arguments: [], environment: ["XQ_CLI_PATH": "/env/xq", "XQ_REPOSITORY": "/env/repo"], defaults: defaults)
        #expect(fromEnv == GUISettings(cliPath: "/env/xq", repositoryPath: "/env/repo"))
        let fromArgs = GUISettings.resolve(
            arguments: ["app", "--xq-path", "/arg/xq", "--repo", "/arg/repo"],
            environment: ["XQ_CLI_PATH": "/env/xq"], defaults: defaults)
        #expect(fromArgs == GUISettings(cliPath: "/arg/xq", repositoryPath: "/arg/repo"))
        let fromSaved = GUISettings.resolve(arguments: [], environment: [:], defaults: defaults)
        #expect(fromSaved == GUISettings(cliPath: "/saved/xq", repositoryPath: "/saved/repo"))
    }
}
