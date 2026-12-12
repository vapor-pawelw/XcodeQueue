import Darwin
import Foundation
import Testing
@testable import XQCore

@Suite struct ClientReliabilityTests {
    @Test func clientConstructionUsesTheDeclaredFileAndDirectoryRoles() throws {
        // An existing directory reveals whether Foundation inferred the URL
        // type from disk. Validation belongs to the asynchronous CLI call.
        let path = FileManager.default.temporaryDirectory.path
        let client = try GUISettings(cliPath: path, repositoryPath: path).makeClient()
        #expect(!client.executable.hasDirectoryPath)
        #expect(client.repository.hasDirectoryPath)
    }

    @Test func childPathKeepsAbsolutePriorityAndAppendsOnlyExistingFallbacks() {
        let inherited = [
            "HOME": "/tmp/home with spaces", "PATH": ":./bin:/custom:/usr/bin::/custom/:/opt/homebrew/bin/:.",
            "OTHER": "unchanged"
        ]
        let result = ProcessCommandRunner.childEnvironment(inherited) { _ in true }
        #expect(result["PATH"] == "/custom:/usr/bin:/opt/homebrew/bin/:/tmp/home with spaces/.local/bin:/usr/local/bin")
        #expect(result["OTHER"] == "unchanged")
        #expect(result["HOME"] == inherited["HOME"])
        let restricted = ProcessCommandRunner.childEnvironment(["HOME": "/fixture", "PATH": "/bin:/usr/bin"]) {
            $0 == "/opt/homebrew/bin"
        }
        #expect(restricted["PATH"] == "/bin:/usr/bin:/opt/homebrew/bin")
        let empty = ProcessCommandRunner.childEnvironment(["HOME": "/unsafe:relative", "PATH": ":."]) { _ in true }
        #expect(empty["PATH"] == "/usr/bin:/bin:/usr/sbin:/sbin:/opt/homebrew/bin:/usr/local/bin")
    }

    @Test func finderChildFindsLocalToolWithoutChangingTheParentOrSearchingTheRepository() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        let parentPath = ProcessInfo.processInfo.environment["PATH"]
        let local = cli.directory.appendingPathComponent(".local/bin")
        let preferred = cli.directory.appendingPathComponent("preferred")
        let tool = "xq-test-helper-\(UUID().uuidString)"
        for (directory, label) in [(local, "local"), (preferred, "preferred"), (cli.repository, "wrong")] {
            try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
            let file = directory.appendingPathComponent(tool)
            try "#!/bin/sh\necho \(label)\n".write(to: file, atomically: true, encoding: .utf8)
            try FileManager.default.setAttributes([.posixPermissions: 0o755], ofItemAtPath: file.path)
        }
        for (prefix, expected) in [("", "local"), (preferred.path, "preferred")] {
            let env = ["HOME": cli.directory.path, "PATH": ".::\(prefix):/usr/bin:/bin:/usr/sbin:/sbin"]
            let result = try await ProcessCommandRunner(environment: env).run(
                executable: URL(fileURLWithPath: "/usr/bin/env"), arguments: [tool],
                workingDirectory: cli.repository, timeout: 5)
            #expect(result.exitCode == 0)
            #expect(result.stdoutString == expected + "\n")
        }
        #expect(ProcessInfo.processInfo.environment["PATH"] == parentPath)
    }

    @Test func concurrentDecodersReadUTCOffsetsAndNanoseconds() async throws {
        let input = Data("""
            ["2001-01-01T00:00:00Z", "2001-01-01T00:00:00.1Z",
             "2001-01-01T05:30:00.123456789+05:30", "2000-12-31T20:30:00.69232-03:30",
             "2000-12-31T19:00:00-05:00", "2001-01-01T00:00:00.000123456Z"]
            """.utf8)
        let expected = [0.0, 0.1, 0.123456789, 0.69232, 0, 0.000123456]
        try await withThrowingTaskGroup(of: [Date].self) { group in
            for _ in 0..<32 {
                group.addTask { try XQDecoding.decoder().decode([Date].self, from: input) }
            }
            for try await dates in group {
                #expect(dates.count == expected.count)
                for (date, seconds) in zip(dates, expected) {
                    #expect(abs(date.timeIntervalSinceReferenceDate - seconds) < 0.000001)
                }
            }
        }
        for bad in ["invalid", "2026-01-15T10:00:00", "2026-01-15T10:00:00.invalidZ"] {
            #expect(XQDecoding.parseDate(bad) == nil)
        }
    }

    @Test func largeQueueAndSingleJobFitWithoutIncreasingLogCapture() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        try cli.setStatus("idle") { queue in
            let row = (queue["jobs"] as! [[String: Any]])[0]
            queue["jobs"] = (1...10_000).map { number in
                var job = row
                job["id"] = "job-\(number)"
                job["sequence"] = number
                job["finished_at"] = "2026-01-15T10:01:03.123456789Z"
                return job
            }
        }
        let status = try await cli.client().queueStatus()
        #expect(status.jobs.count == 10_000)
        #expect(status.jobs.last?.id == "job-10000")

        try cli.setStatus("job", as: "job.json") { single in
            var job = single["job"] as! [String: Any]
            let diagnostic = (job["asset_diagnostics"] as! [[String: Any]])[0]
            job["asset_diagnostics"] = Array(repeating: diagnostic, count: 20_866)
            single["job"] = job
        }
        let job = try await cli.client().jobStatus("job-3")
        #expect(job.assetDiagnostics?.count == 20_866)

        // The same bytes must still be cut on a non-status request.
        try FileManager.default.copyItem(
            at: cli.directory.appendingPathComponent("status.json"),
            to: cli.directory.appendingPathComponent("logs.txt"))
        let result = try await ProcessCommandRunner().run(
            executable: cli.executable, arguments: XQCommand.logs("job-1", tail: 200).arguments,
            workingDirectory: cli.repository, timeout: 10)
        #expect(result.truncated)
        #expect(result.stdout.count == 4 * 1024 * 1024)
        await #expect(throws: XQError.malformedOutput(command: "logs", detail: "output exceeded the size limit")) {
            try await cli.client().logs("job-1")
        }
    }

    @Test(arguments: [32, 16 * 1024 * 1024])
    func truncatedStatusReportsTheLimitBeforeProbingTheSchema(limit: Int) async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        try cli.setStatus("idle")
        let file = try FileHandle(forWritingTo: cli.directory.appendingPathComponent("status.json"))
        try file.truncate(atOffset: UInt64(limit) + 1)
        try file.close()
        let client = XQClient(executable: cli.executable, repository: cli.repository,
                              runner: limit == 32 ? ProcessCommandRunner(captureLimit: limit) : ProcessCommandRunner())
        await #expect(throws: XQError.malformedOutput(command: "status", detail: "output exceeded the size limit")) {
            try await client.queueStatus()
        }
    }

    @Test func aNulByteCannotSilentlyShortenAnArgument() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        await #expect(throws: POSIXError(.EINVAL)) {
            try await ProcessCommandRunner().run(
                executable: cli.executable, arguments: ["logs", "job-1\0other"],
                workingDirectory: cli.repository, timeout: 1)
        }
        #expect(cli.calls().isEmpty)
    }

    @Test func drainsBothStreamsEvenAfterTruncation() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        try Data(repeating: 65, count: 512 * 1024).write(to: cli.repository.appendingPathComponent("file"))
        let result = try await ProcessCommandRunner(captureLimit: 1234).run(
            executable: URL(fileURLWithPath: "/bin/sh"),
            arguments: ["-c", "/bin/cat file >&2 & /bin/cat file; wait; exit 17"],
            workingDirectory: cli.repository, timeout: 5)
        #expect(result.exitCode == 17 && !result.timedOut)
        #expect(result.truncated)
        #expect(result.stdout == Data(repeating: 65, count: 1234))
        #expect(result.stderr == result.stdout)
    }

    @Test(arguments: [true, false])
    func timeoutBoundsUncooperativeClientsAndInheritedPipes(ignoreTerm: Bool) async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        // The helper inherits both pipes, and must survive even if the client
        // ignores TERM. Finite sleeps keep the fixture safe on a regression.
        let script = """
            (/bin/sleep 1; echo survived > worker) &
            echo $$ > client
            \(ignoreTerm ? "trap '' TERM; exec /bin/sleep 5" : "exit 0")
            """
        let start = ContinuousClock.now
        let result = try await ProcessCommandRunner().run(
            executable: URL(fileURLWithPath: "/bin/sh"), arguments: ["-c", script],
            workingDirectory: cli.repository, timeout: 0.25)
        #expect(result.timedOut)
        #expect(start.duration(to: .now) < .seconds(2))
        let pid = try #require(pid_t(String(contentsOf: cli.repository.appendingPathComponent("client"),
                                            encoding: .utf8).trimmingCharacters(in: .whitespacesAndNewlines)))
        let marker = cli.repository.appendingPathComponent("worker")
        for _ in 0..<100 where !FileManager.default.fileExists(atPath: marker.path) {
            try await Task.sleep(for: .milliseconds(25))
        }
        #expect(FileManager.default.fileExists(atPath: marker.path))
        #expect(kill(pid, 0) == -1 && errno == ESRCH)
    }
}
