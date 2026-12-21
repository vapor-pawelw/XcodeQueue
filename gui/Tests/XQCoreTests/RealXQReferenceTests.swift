import Foundation
import Testing
@testable import XQCore

/// Drives the real `xq` binary: jobs submitted like an agent would, read and
/// controlled by the GUI model, then addressed by the same `job-N` text the GUI
/// offers to copy. Set `XQ_BIN` to a built binary (`go build -o /tmp/xq ./cmd/xq`).
/// Set `XQ_OLD_BIN` to a binary built before durable numbering (commit 3c5475f)
/// to prove the same flow with the opaque ids an older xq returns.
/// `XQ_PRE_GUARD_BIN` exercises a numbered xq with only guarded abort (8bc2a52).
private let realXQ: String? = ProcessInfo.processInfo.environment["XQ_BIN"]
private let oldXQ: String? = ProcessInfo.processInfo.environment["XQ_OLD_BIN"]
private let preGuardXQ: String? = ProcessInfo.processInfo.environment["XQ_PRE_GUARD_BIN"]

/// Simulate a redirect in the last gap between GUI validation and CLI discovery.
private struct RedirectCancel: CommandRunning {
    let executable: URL
    let repository: URL

    func run(executable: URL, arguments: [String], workingDirectory: URL, timeout: TimeInterval) async throws -> CommandResult {
        let redirect = arguments.first == "cancel"
        return try await ProcessCommandRunner().run(
            executable: redirect ? self.executable : executable, arguments: arguments,
            workingDirectory: redirect ? repository : workingDirectory, timeout: timeout)
    }
}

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
        try await scenario(xq: realXQ!, expectNumbered: true, guardedCancel: true)
    }

    @Test(.enabled(if: realXQ != nil, "set XQ_BIN to a built xq binary"))
    func diagnosticReportReadsUnregisteredAndPooledQueuesWithoutChangingThem() async throws {
        let queue = try RealQueue(xq: realXQ!)
        defer { queue.cleanUp() }
        let model = QueueViewModel(settings: GUISettings(cliPath: queue.wrapper.path, repositoryPath: queue.repo.path))
        await model.refresh()
        let missing = try await model.diagnosticReport()
        #expect(missing.contains("unregistered"))
        #expect(!missing.contains(queue.root.path))
        try queue.xq("init", "--builder-pool")
        try queue.xq("pause")
        await model.refresh()
        let before = try queue.xq("doctor", "--json")
        let count = queue.recordedCalls().count
        let text = try await model.diagnosticReport()
        let calls = queue.recordedCalls().dropFirst(count)
        #expect(calls.sorted() == ["--version", "agents --json", "doctor --json"])
        #expect(try queue.xq("doctor", "--json") == before)
        let report = try #require(JSONSerialization.jsonObject(with: Data(text.utf8)) as? [String: Any])
        let status = try #require(report["queue"] as? [String: Any])
        #expect(status["dispatch_state"] as? String == "paused")
        #expect(status["queued_count"] as? Int == 0)
        #expect((status["builders"] as? [[String: Any]])?.compactMap { $0["id"] as? String } == ["slot-1", "slot-2"])
        #expect(report["cli_version"] as? String == String(try queue.xq("--version").dropFirst(3)))
        #expect(!text.contains(queue.root.path) && !text.contains("feature/refs"))
    }

    @Test(.enabled(if: realXQ != nil, "set XQ_BIN to a built xq binary"))
    func namedJobKeepsItsBranchAndPurposeFromSubmissionThroughHistory() async throws {
        let queue = try RealQueue(xq: realXQ!); defer { queue.cleanUp() }
        try queue.xq("init")
        try queue.xq("pause")
        let ref = try queue.xq("run", "--title", "Przelicz rabaty koszyka offline po połączeniu",
                               "--branch-label", "Odzyskiwanie koszyka offline",
                               "--description", "Sprawdź kwotę po połączeniu.", "--", "/bin/echo", "complete")
        let model = QueueViewModel(settings: GUISettings(cliPath: queue.wrapper.path, repositoryPath: queue.repo.path))
        await model.refresh()
        let job = try #require(model.queuedJobs.first)
        #expect(job.heading() == JobTitle(headline: "Przelicz rabaty koszyka offline…", detail: "feature/refs"))
        #expect(job.gitBranch == "feature/refs")
        #expect(job.purpose == "Sprawdź kwotę po połączeniu.")
        model.selectedJobID = ref
        try queue.xq("resume")
        try queue.xq("wait", ref, "--timeout", "30s")
        await model.refresh()
        #expect(model.logText?.trimmingCharacters(in: .newlines) == "complete")
        #expect(model.selectedJob?.heading() == job.heading())
        let results = JobSearch(text: "kwotę", branch: "feature/refs").results(
            active: model.runningJobs, queued: model.queuedJobs, history: model.historyJobs)
        #expect(results.firstMatchID == ref)
        #expect(results.historyByBranch.first?.label == job.gitBranch)
    }

    @Test(.enabled(if: realXQ != nil, "set XQ_BIN to a built xq binary"))
    func redirectedCommandRefusesTheOtherQueuesJobOne() async throws {
        let a = try RealQueue(xq: realXQ!); defer { a.cleanUp() }
        let b = try RealQueue(xq: realXQ!); defer { b.cleanUp() }
        for queue in [a, b] {
            try queue.xq("init", "--use-main-worktree")
            try queue.xq("pause")
            #expect(try queue.xq("run", "--", "/usr/bin/true") == "job-1")
        }
        let redirect = RedirectCancel(executable: b.wrapper, repository: b.repo)
        let model = QueueViewModel(settings: GUISettings(cliPath: a.wrapper.path, repositoryPath: a.repo.path),
                                   runner: { redirect })
        await model.refresh()
        let displayed = try #require(model.queuedJobs.first)
        let token = try #require(displayed.controlToken)
        await model.cancelAction(for: displayed)()
        #expect(model.actionError?.contains("queue or job changed") == true)
        #expect(b.recordedCalls().filter { $0.hasPrefix("cancel ") } == ["cancel job-1 --if-queued --if-job \(token)"])
        for queue in [a, b] {
            let client = XQClient(executable: queue.wrapper, repository: queue.repo)
            let status = try await client.queueStatus()
            #expect(status.paused && status.jobs.first?.phase == .queued)
        }
    }

    @Test(.enabled(if: preGuardXQ != nil, "set XQ_PRE_GUARD_BIN to an xq built from 8bc2a52"))
    func numberedXQWithoutGuardRequiresConfirmation() async throws {
        try await scenario(xq: preGuardXQ!, expectNumbered: true, guardedCancel: false)
    }

    @Test(.enabled(if: realXQ != nil, "set XQ_BIN to a built xq binary"))
    func realPoolCleanupRequiresAFreshPreview() async throws {
        let queue = try RealQueue(xq: realXQ!); defer { queue.cleanUp() }
        try queue.xq("init", "--builder-pool")
        let ref = try queue.xq("run", "--isolated", "--", "/bin/sh", "-ec",
                               #"mkdir -p "$XQ_SLOT_OUTPUT_DIR/DerivedData"; printf test > "$XQ_SLOT_OUTPUT_DIR/DerivedData/marker""#)
        try queue.xq("wait", ref, "--timeout", "30s")
        try queue.xq("pause")
        let model = QueueViewModel(settings: GUISettings(cliPath: queue.wrapper.path, repositoryPath: queue.repo.path))
        await model.refresh()
        await model.previewCleanup()
        guard case .preview(let preview) = model.cleanup else { Issue.record("\(model.cleanup)"); return }
        let path = try #require(preview.entries.first?.path)
        let token = try #require(preview.previewToken)
        #expect(preview.estimatedBytes == 4 && preview.entries.count == 1)
        let dir = URL(fileURLWithPath: path, isDirectory: true)
        let marker = dir.appendingPathComponent("DerivedData/marker")
        let added = dir.appendingPathComponent("added")
        try "extra".write(to: added, atomically: true, encoding: .utf8)
        await model.confirmCleanup(model.cleanupSessionID)
        guard case .failed(let reason) = model.cleanup else { Issue.record("\(model.cleanup)"); return }
        #expect(reason.contains("preview changed"))
        #expect(try String(contentsOf: marker, encoding: .utf8) == "test")
        #expect(try String(contentsOf: added, encoding: .utf8) == "extra")
        await model.previewCleanup()
        guard case .preview(let fresh) = model.cleanup else { Issue.record("\(model.cleanup)"); return }
        let freshToken = try #require(fresh.previewToken)
        #expect(freshToken != token && fresh.estimatedBytes == 9)
        await model.confirmCleanup(model.cleanupSessionID)
        guard case .finished(let result) = model.cleanup else { Issue.record("\(model.cleanup)"); return }
        #expect(result.applied == true && result.failures.isEmpty && result.entries == fresh.entries)
        #expect(!FileManager.default.fileExists(atPath: path))
        #expect(queue.recordedCalls().filter { $0.hasPrefix("clean --apply") } == [
            "clean --apply --if-preview \(token) --json", "clean --apply --if-preview \(freshToken) --json",
        ])
    }

    @Test(.enabled(if: oldXQ != nil, "set XQ_OLD_BIN to an xq built from 3c5475f"))
    func olderXQOpaqueIDsStillResolve() async throws {
        try await scenario(xq: oldXQ!, expectNumbered: false, guardedCancel: false)
    }

    @Test(.enabled(if: realXQ != nil, "set XQ_BIN to a built xq binary"))
    func deeperOutputFindsCompilerErrorBeforeSummary() async throws {
        let queue = try RealQueue(xq: realXQ!); defer { queue.cleanUp() }
        try queue.xq("init")
        // Fewer than 2,000 lines but more than 1 MiB. The oldest marker must
        // stay outside the CLI's byte window even after expanding Find.
        let reference = try queue.xq("run", "--", "/usr/bin/awk", #"""
            BEGIN {
                print "outside byte window"
                for (i = 1; i <= 1100; i++) printf "%01024d\n", i
                print "App.swift:12:8: error: cannot find symbol"
                for (i = 1; i <= 250; i++) print "summary", i
                exit 1
            }
            """#)
        let client = XQClient(executable: queue.wrapper, repository: queue.repo)
        try await until("failed build") { (try? await client.jobStatus(reference))?.isTerminal == true }
        let model = QueueViewModel(settings: GUISettings(cliPath: queue.wrapper.path, repositoryPath: queue.repo.path))
        model.selectedJobID = reference
        await model.refresh()
        #expect(model.selectedJob?.outcome == .failed)
        let query = "error:"
        let recent = try #require(model.logText)
        #expect(recent.split(separator: "\n").count == 200)
        #expect(LogSearch(query, in: recent).count == 0)
        await model.requestLogDepth(.expanded, for: reference)
        let expanded = try #require(model.logText)
        #expect(expanded.utf8.count <= 1 << 20)
        #expect(!expanded.contains("outside byte window"))
        #expect(LogSearch(query, in: expanded).count == 1)
        #expect(expanded.split(separator: "\n").suffix(251).first == "App.swift:12:8: error: cannot find symbol")
        await model.requestLogDepth(.standard, for: reference)
        #expect(model.logText == recent)
        #expect(queue.recordedCalls().filter { $0.hasPrefix("logs ") } == [
            "logs \(reference) --tail 200", "logs \(reference) --tail 2000", "logs \(reference) --tail 200",
        ])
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
    private func scenario(xq: String, expectNumbered: Bool, guardedCancel: Bool) async throws {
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
        #expect(model.queuedJobs.first?.gitBranch == "feature/refs")
        #expect(model.queuedJobs.first?.shortCommit.count == 8)
        // The reference is the CLI's own identifier, whichever form it takes.
        #expect(model.status?.jobs.allSatisfy { $0.id == $0.reference } == true)
        #expect(model.status?.jobs.map(\.sequence) == [1, 2, 3])
        #expect(expectNumbered == (model.status?.jobs.allSatisfy { !$0.showsSequence } == true))

        // Log following reads the running job through its reference.
        model.selectedJobID = live
        try await until("live output") { await model.refresh(); return model.logText?.contains("live-output") == true }

        // A support report can identify a numbered job but must redact a
        // legacy ID without losing the rest of the live queue's diagnostics.
        let report = try await model.diagnosticReport()
        let document = try JSONSerialization.jsonObject(with: Data(report.utf8)) as? [String: Any]
        let doctor = document?["queue"] as? [String: Any]
        #expect(doctor?["active_job_id"] as? String == (expectNumbered ? live : "opaque"))
        #expect(!report.contains("live-output") && !report.contains(queue.root.path))
        if !expectNumbered { #expect(!report.contains(live)) }

        // What an agent does with the copied text.
        let agentView = try queue.xq("status", model.selectedJob!.reference, "--json")
        #expect(agentView.contains("\"id\":\"\(live)\"") || agentView.contains("\"id\": \"\(live)\""))
        #expect(try queue.xq("logs", live, "--tail", "5").contains("live-output"))

        // Only a CLI advertising the guard can cancel a waiting job in one click.
        #expect((model.status?.guardedCancel == true) == guardedCancel)
        let waitingJob = try #require(model.queuedJobs.first)
        #expect((waitingJob.controlToken != nil) == guardedCancel)
        await model.cancelAction(for: waitingJob)()
        if guardedCancel {
            #expect(model.pendingConfirmation == nil)
        } else {
            let queued = try #require(model.pendingConfirmation)
            #expect(queued.action == .cancelQueuedWithoutGuard && queued.jobID == waiting)
            #expect(!queue.recordedCalls().contains { $0.hasPrefix("cancel ") })
            await model.confirm(queued)
        }
        try await until("waiting job cancelled") {
            await model.refresh()
            return model.historyJobs.contains { $0.reference == waiting && $0.outcome == .cancelled }
        }
        let active = try #require(model.activeJob)
        await model.cancelAction(for: active)()
        let confirmation = try #require(model.pendingConfirmation)
        #expect(confirmation.action == .cancelActive && confirmation.jobID == active.id)
        await model.confirm(confirmation)
        try await until("live job cancelled") {
            await model.refresh()
            return model.historyJobs.contains { $0.reference == live && $0.outcome == .cancelled }
        }

        let calls = queue.recordedCalls()
        #expect(calls.contains("logs \(live) --tail 200"))
        func guardArguments(_ job: Job) -> String {
            job.controlToken.map { " --if-job \($0)" } ?? ""
        }
        let waitingCancel = "cancel \(waiting)" + (guardedCancel ? " --if-queued" : "") + guardArguments(waitingJob)
        #expect(calls.filter { $0.hasPrefix("cancel ") } == [waitingCancel, "cancel \(live)" + guardArguments(active)])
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

        try queue.xq("pause")
        let next = try queue.xq("run", "--", "sh", "-c", "echo next-output; sleep 60")
        await model.refresh()
        let staleRow = try #require(model.queuedJobs.first { $0.id == next })
        let cancel = model.cancelAction(for: staleRow)
        try queue.xq("resume")
        // A separate client observes dispatch while the GUI still shows a waiting job.
        let observer = try model.settings.makeClient()
        try await until("next job running") {
            (try? await observer.jobStatus(next).phase) == .running
        }
        await cancel()
        if guardedCancel {
            #expect(model.actionError?.contains("no longer queued") == true)
            #expect(queue.recordedCalls().filter { $0.hasPrefix("cancel \(next)") }
                == ["cancel \(next) --if-queued" + guardArguments(staleRow)])
        } else {
            let queued = try #require(model.pendingConfirmation)
            #expect(queued.action == .cancelQueuedWithoutGuard)
            await model.confirm(queued)
            #expect(!queue.recordedCalls().contains { $0.hasPrefix("cancel \(next)") })
        }
        #expect(model.actionErrorTitle.contains("\(next) started"))
        #expect(model.pendingConfirmation == nil)
        #expect(model.activeJob?.id == next && model.activeJob?.phase == .running)
        model.requestAbortAndPause()
        let pause = try #require(model.pendingConfirmation)
        #expect(pause.action == (expectNumbered ? .abortAndPause : .abortCurrentAndPause))
        await model.confirm(pause)
        try await until("next job cancelled and queue paused") {
            await model.refresh()
            return model.status?.paused == true && model.historyJobs.contains { $0.id == next && $0.outcome == .cancelled }
        }
        let expectedPause = expectNumbered ? "pause --abort --if-active \(next)" + guardArguments(staleRow) : "pause --abort"
        #expect(queue.recordedCalls().filter { $0.hasPrefix("pause ") } == [expectedPause])
    }
}
