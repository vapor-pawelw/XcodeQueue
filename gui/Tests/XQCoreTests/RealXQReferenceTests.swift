import Foundation
import Testing
@testable import XQCore

/// Drives the real `xq` binary: jobs submitted like an agent would, read and
/// controlled by the GUI model, then addressed by the same `job-N` text the GUI
/// offers to copy. Set `XQ_BIN` to a built binary (`go build -o /tmp/xq ./cmd/xq`).
/// Set `XQ_OLD_BIN` to a binary built before durable numbering (commit 3c5475f)
/// to prove the same flow with the opaque ids an older xq returns.
private let realXQ: String? = ProcessInfo.processInfo.environment["XQ_BIN"]
private let oldXQ: String? = ProcessInfo.processInfo.environment["XQ_OLD_BIN"]

private struct RealQueue {
    let root: URL
    var home: URL { root.appendingPathComponent("home", isDirectory: true) }
    var repo: URL { root.appendingPathComponent("repo", isDirectory: true) }
    var wrapper: URL { root.appendingPathComponent("xq wrapper.sh") }
    var calls: URL { root.appendingPathComponent("calls.log") }

    init(xq: String) throws {
        let fm = FileManager.default
        root = fm.temporaryDirectory.appendingPathComponent("xq refs \(UUID().uuidString)", isDirectory: true)
        try fm.createDirectory(at: home, withIntermediateDirectories: true)
        try fm.createDirectory(at: repo, withIntermediateDirectories: true)
        // Records each invocation, then runs the real binary inside the sandboxed HOME.
        try """
        #!/bin/sh
        echo "$*" >> '\(calls.path)'
        HOME='\(home.path)' XDG_STATE_HOME= XDG_DATA_HOME= XQ_TEST_IDLE_TIMEOUT=1s XQ_TEST_POLL_INTERVAL=100ms \
        exec '\(xq)' "$@"
        """.write(to: wrapper, atomically: true, encoding: .utf8)
        try fm.setAttributes([.posixPermissions: 0o755], ofItemAtPath: wrapper.path)
        try run("/usr/bin/git", ["init", "-q", "-b", "feature/refs"])
        try run("/usr/bin/git", ["-c", "user.email=t@example.com", "-c", "user.name=t",
                                 "commit", "-q", "--allow-empty", "-m", "init"])
    }

    func cleanUp() { try? FileManager.default.removeItem(at: root) }

    @discardableResult
    func run(_ executable: String, _ args: [String], in directory: URL? = nil) throws -> String {
        let p = Process()
        p.executableURL = URL(fileURLWithPath: executable)
        p.arguments = args
        p.currentDirectoryURL = directory ?? repo
        let out = Pipe()
        p.standardOutput = out
        p.standardError = FileHandle.nullDevice
        try p.run()
        let data = out.fileHandleForReading.readDataToEndOfFile()
        p.waitUntilExit()
        guard p.terminationStatus == 0 else { throw XQError.launchFailed("\(executable) \(args) exited \(p.terminationStatus)") }
        return String(decoding: data, as: UTF8.self).trimmingCharacters(in: .whitespacesAndNewlines)
    }

    /// An agent's view: the same CLI, given only the text the GUI copies.
    @discardableResult func xq(_ args: String...) throws -> String { try run(wrapper.path, args) }

    func recordedCalls() -> [String] {
        ((try? String(contentsOf: calls, encoding: .utf8)) ?? "").split(separator: "\n").map(String.init)
    }
}

@MainActor
@Suite struct RealXQReferenceTests {
    private func until(_ what: String, timeout: Double = 40, _ condition: () async -> Bool) async throws {
        let deadline = Date().addingTimeInterval(timeout)
        while Date() < deadline {
            if await condition() { return }
            try await Task.sleep(for: .milliseconds(150))
        }
        Issue.record("timed out waiting for \(what)")
        throw CancellationError()
    }

    @Test(.enabled(if: realXQ != nil, "set XQ_BIN to a built xq binary"))
    func currentXQNumberedReferencesResolve() async throws {
        try await scenario(xq: realXQ!, expectNumbered: true)
    }

    @Test(.enabled(if: oldXQ != nil, "set XQ_OLD_BIN to an xq built from 3c5475f"))
    func olderXQOpaqueIDsStillResolve() async throws {
        try await scenario(xq: oldXQ!, expectNumbered: false)
    }

    @Test(.enabled(if: realXQ != nil, "set XQ_BIN to a built xq binary"))
    func snapshotContextSurvivesAJobFromAnotherWorktree() async throws {
        let queue = try RealQueue(xq: realXQ!); defer { queue.cleanUp() }
        let linked = queue.root.appendingPathComponent("task worktree", isDirectory: true)
        try queue.run("/usr/bin/git", ["worktree", "add", "-q", "-b", "task", linked.path])
        let app = linked.appendingPathComponent("Team App", isDirectory: true)
        try FileManager.default.createDirectory(at: app, withIntermediateDirectories: true)
        try "private-output\n".write(to: app.appendingPathComponent("input.txt"), atomically: true, encoding: .utf8)

        try queue.xq("init", "--builder-pool")
        let reference = try queue.run(queue.wrapper.path, [
            "run", "--snapshot", "--include", "Team App/input.txt", "--isolated", "--request-id", "private-request",
            "--", "/bin/cat", "input.txt",
        ], in: app)
        #expect(try queue.xq("wait", reference, "--timeout", "30s").contains("snapshot commit"))
        #expect(try queue.xq("logs", reference) == "private-output")

        let client = XQClient(executable: queue.wrapper, repository: queue.repo)
        let status = try await client.queueStatus()
        let job = try await client.jobStatus(reference)
        #expect(status.jobs == [job])
        #expect(job.reference == reference && job.outcome == .succeeded && job.exitCode == 0)
        let physicalWorktree = try queue.run("/bin/pwd", ["-P"], in: linked)
        #expect(job.sourcePath == physicalWorktree)
        #expect(job.workingDir == "Team App" && job.sourceMode == "snapshot" && job.isolated == true)
        let before = queue.recordedCalls()
        let summary = job.agentSummary(repositoryPath: queue.repo.path)
        #expect(summary.contains("Repository: \(queue.repo.path)\nWorktree: \(job.sourcePath)"))
        #expect(summary.contains("Commit: \(job.commit)\nInput: Snapshot\nIsolated: Yes"))
        #expect(!summary.contains("private-") && !summary.contains("input.txt"))
        #expect(queue.recordedCalls() == before)
    }

    /// Submit three jobs like an agent, then drive the GUI model with whatever
    /// ids that xq returned. Every command and copied text must be those ids.
    private func scenario(xq: String, expectNumbered: Bool) async throws {
        let queue = try RealQueue(xq: xq); defer { queue.cleanUp() }
        try queue.xq("init")
        let done = try queue.xq("run", "--", "sh", "-c", "echo done-output")
        try queue.xq("wait", done, "--timeout", "30s")
        let live = try queue.xq("run", "--", "sh", "-c", "echo live-output; sleep 60")
        let waiting = try queue.xq("run", "--", "bazel", "test", "//app:tests")
        if expectNumbered {
            #expect([done, live, waiting] == ["job-1", "job-2", "job-3"])
        } else {
            #expect(Set([done, live, waiting]).count == 3 && ![done, live, waiting].contains { $0 == "job-1" || $0 == "job-2" },
                    "the older xq returns opaque ids: \([done, live, waiting])")
        }

        let model = QueueViewModel(settings: GUISettings(cliPath: queue.wrapper.path, repositoryPath: queue.repo.path))
        try await until("live job running") {
            await model.refresh()
            return model.runningJobs.map(\.reference) == [live]
        }
        #expect(model.queuedJobs.map(\.reference) == [waiting])
        #expect(model.historyJobs.map(\.reference) == [done])
        let history = try #require(model.historyJobs.first)
        let summary = history.agentSummary(repositoryPath: model.snapshot?.worktreePath)
        #expect(summary.hasPrefix("XcodeQueue job: \(done)\n"))
        #expect(history.inputLabel == nil && history.isolationLabel == nil && history.workingDir == nil)
        #expect(!summary.contains("done-output"))
        #expect(model.queuedJobs.first?.title.headline == "bazel test //app:tests")
        #expect(model.runningJobs.first?.title.headline == "sh -c · echo live-output; sleep 60")
        #expect(model.queuedJobs.first?.branchLabel == "feature/refs")
        #expect(model.queuedJobs.first?.shortCommit.count == 8)
        // The reference is the CLI's own identifier, whichever form it takes.
        #expect(model.status?.jobs.allSatisfy { $0.id == $0.reference } == true)
        #expect(model.status?.jobs.map(\.sequence) == [1, 2, 3])
        #expect(expectNumbered == (model.status?.jobs.allSatisfy { !$0.showsSequence } == true))

        // Log following reads the running job through its reference.
        model.selectedJobID = live
        try await until("live output") { await model.refresh(); return model.logText?.contains("live-output") == true }

        // What an agent does with the copied text.
        let agentView = try queue.xq("status", model.selectedJob!.reference, "--json")
        #expect(agentView.contains("\"id\":\"\(live)\"") || agentView.contains("\"id\": \"\(live)\""))
        #expect(try queue.xq("logs", live, "--tail", "5").contains("live-output"))

        // Controls: the queued job, then the active job after confirmation.
        await model.cancel(try #require(model.queuedJobs.first))
        try await until("waiting job cancelled") {
            await model.refresh()
            return model.historyJobs.contains { $0.reference == waiting && $0.outcome == .cancelled }
        }
        let active = try #require(model.activeJob)
        await model.cancel(active)
        let confirmation = try #require(model.pendingConfirmation)
        #expect(confirmation.action == .cancelActive && confirmation.jobID == active.id)
        await model.confirm(confirmation)
        try await until("live job cancelled") {
            await model.refresh()
            return model.historyJobs.contains { $0.reference == live && $0.outcome == .cancelled }
        }

        let calls = queue.recordedCalls()
        #expect(calls.contains("logs \(live) --tail 200"))
        #expect(calls.contains("cancel \(waiting)"))
        #expect(calls.contains("cancel \(live)"))
        let targets = calls.compactMap { call -> String? in
            let words = call.split(separator: " ").map(String.init)
            return ["logs", "cancel"].contains(words.first ?? "") ? words.dropFirst().first : nil
        }
        #expect(!targets.isEmpty && targets.allSatisfy { [done, live, waiting].contains($0) },
                "only ids the CLI returned reach logs and cancel: \(targets)")
        if expectNumbered {
            #expect(targets.allSatisfy { $0.range(of: #"^job-[1-9][0-9]*$"#, options: .regularExpression) != nil })
        }

        // History keeps every completed job, and its captured output.
        #expect(Set(model.historyJobs.map(\.reference)) == [done, live, waiting])
        model.selectedJobID = done
        try await until("history output") { await model.refresh(); return model.logText?.contains("done-output") == true }

        let next = try queue.xq("run", "--", "sh", "-c", "echo next-output; sleep 60")
        try await until("next job running") {
            await model.refresh()
            return model.activeJob?.id == next && model.activeJob?.phase == .running
        }
        model.requestAbortAndPause()
        let pause = try #require(model.pendingConfirmation)
        #expect(pause.action == (expectNumbered ? .abortAndPause : .abortCurrentAndPause))
        await model.confirm(pause)
        try await until("next job cancelled and queue paused") {
            await model.refresh()
            return model.status?.paused == true && model.historyJobs.contains { $0.id == next && $0.outcome == .cancelled }
        }
        let expectedPause = expectNumbered ? "pause --abort --if-active \(next)" : "pause --abort"
        #expect(queue.recordedCalls().filter { $0.hasPrefix("pause ") } == [expectedPause])
    }
}
