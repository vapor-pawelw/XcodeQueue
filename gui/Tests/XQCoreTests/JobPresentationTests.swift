import Foundation
import Testing
@testable import XQCore

@Suite struct JobTitleTests {
    private func title(_ argv: String...) -> JobTitle { JobTitle(argv: argv) }

    @Test func xcodebuildNamesActionAndScheme() {
        #expect(title("xcodebuild", "test", "-scheme", "Team App")
            == JobTitle(headline: "xcodebuild test Team App"))
        #expect(title("xcodebuild", "-scheme", "App").headline == "xcodebuild build App", "no action means build")
        #expect(title("xcodebuild", "build-for-testing", "test-without-building", "-scheme", "App").headline
            == "xcodebuild build-for-testing test-without-building App")
    }

    @Test func xcodebuildDetailKeepsWorkspaceConfigurationAndDestinationName() {
        let t = title("/usr/bin/xcodebuild", "-workspace", "Apps/Mobile.xcworkspace", "-scheme", "App",
                      "-configuration", "Debug", "-destination", "platform=iOS Simulator,name=iPhone 16",
                      "-testPlan", "Smoke", "test", "ENABLE_X=1")
        #expect(t.headline == "xcodebuild test App")
        #expect(t.detail == "Mobile · Smoke · Debug · iPhone 16")
        let same = title("xcodebuild", "-workspace", "App.xcworkspace", "-scheme", "App", "build")
        #expect(same.detail == nil, "a container named like the scheme adds nothing")
        #expect(title("xcodebuild", "-project", "Legacy.xcodeproj", "clean", "build").headline
            == "xcodebuild clean build Legacy")
        #expect(title("xcodebuild", "-showBuildSettings", "-scheme", "App").headline
            == "xcodebuild showBuildSettings App")
        #expect(title("xcodebuild", "-version").headline == "xcodebuild version")
    }

    @Test func launchWrappersAreSkipped() {
        #expect(title("xcrun", "--sdk", "iphoneos", "xcodebuild", "test", "-scheme", "App").headline
            == "xcodebuild test App")
        #expect(title("env", "-i", "FOO=1", "BAR=2", "xcodebuild", "-scheme", "App").headline
            == "xcodebuild build App")
        #expect(title("CI=1", "/opt/bin/bazel", "build", "//x:y").headline == "bazel build //x:y")
    }

    @Test func bazelShowsCommandTargetAndConfig() {
        #expect(title("bazel", "test", "//app:tests") == JobTitle(headline: "bazel test //app:tests"))
        let t = title("bazelisk", "--output_base=/tmp/b", "build", "--config=ios", "-c", "opt",
                      "//app:app", "//lib:lib", "//lib:other")
        #expect(t.headline == "bazel build //app:app +2")
        #expect(t.detail == "ios · opt")
        #expect(title("bazel", "run", "//tools:gen", "--", "--out", "x").headline == "bazel run //tools:gen",
                "program arguments after -- are not targets")
        #expect(title("bazel", "test", "--", "//a/...", "-//a/skip").headline == "bazel test //a/...")
        #expect(title("bazel", "--batch").headline == "bazel --batch", "no command falls back to the plain form")
    }

    @Test func scriptsUseTheScriptNameAndLeadingArguments() {
        #expect(title("/repo/scripts/ci.sh", "--lane", "ios").headline == "ci.sh --lane ios")
        #expect(title("bash", "-x", "scripts/test.sh", "unit").headline == "test.sh unit")
        #expect(title("python3.12", "tools/gen.py", "--all").headline == "gen.py --all")
        #expect(title("python3", "-m", "pytest", "tests").headline == "python3 -m pytest tests")
        #expect(title("sh", "-c", "echo start\nsleep 5").headline == "sh -c · echo start")
        #expect(title("bash").headline == "bash")
    }

    @Test func otherProgramsKeepAFewArgumentsAndMarkTheRest() {
        #expect(title("make", "test").headline == "make test")
        #expect(title("swift", "test", "--filter", "FooTests").headline == "swift test --filter FooTests")
        #expect(title("tool", "a", "b", "c", "d", "e").headline == "tool a b c …")
        #expect(title("tool", "/very/long/path/to/Input.json", "KEY=/a/b").headline == "tool Input.json KEY=/a/b")
        let long = String(repeating: "x", count: 80)
        #expect(title("tool", long).headline.count <= "tool ".count + 32)
        #expect(JobTitle(argv: []) == .unnamed)
    }

    @Test func distinctCommandsGetDistinctTitles() {
        let titles = [
            ["xcodebuild", "test", "-scheme", "Team App"], ["xcodebuild", "build", "-scheme", "Team App"],
            ["bazel", "test", "//app:tests"], ["bazel", "build", "//app:tests"], ["scripts/lint.sh"], ["scripts/ci.sh", "ios"],
        ].map { JobTitle(argv: $0).headline }
        #expect(Set(titles).count == titles.count)
    }
}

@MainActor
@Suite struct JobPresentationTests {
    private func job(_ transform: (inout [String: Any]) -> Void = { _ in }, fixture: String = "active", index: Int = 0) throws -> Job {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        var object = try JSONSerialization.jsonObject(with: cli.fixture(fixture)) as! [String: Any]
        if var single = object["job"] as? [String: Any] {
            transform(&single)
            let data = try JSONSerialization.data(withJSONObject: ["schema_version": 1, "job": single])
            return try XQDecoding.decoder().decode(SingleJobStatus.self, from: data).job
        }
        var jobs = object["jobs"] as! [[String: Any]]
        transform(&jobs[index])
        object["jobs"] = jobs
        let data = try JSONSerialization.data(withJSONObject: object)
        return try XQDecoding.decoder().decode(QueueStatus.self, from: data).jobs[index]
    }

    @Test func referenceIsAlwaysTheIdentifierTheCLIReturned() throws {
        let current = try job()
        #expect(current.reference == "job-1" && current.sequenceLabel == "#1")
        #expect(!current.showsSequence, "job-N matching its sequence needs no extra number")
        let legacy = try job { $0["id"] = "job-aB3xyz"; $0["sequence"] = 42 }
        #expect(legacy.reference == "job-aB3xyz", "an older xq's opaque id is never rewritten to job-42")
        #expect(legacy.sequenceLabel == "#42" && legacy.showsSequence, "the human number is shown separately")
        let mismatch = try job { $0["id"] = "job-5"; $0["sequence"] = 9 }
        #expect(mismatch.reference == "job-5" && mismatch.showsSequence)
        let none = try job { $0["id"] = "odd"; $0["sequence"] = 0 }
        #expect(none.reference == "odd" && none.sequenceLabel == nil && !none.showsSequence)
    }

    @Test func branchAndCommitLabels() throws {
        let branch = try job()
        #expect(branch.gitBranch == "feature/queue" && branch.hasBranch)
        #expect(branch.shortCommit == "01234567" && branch.commit.count == 40)
        let detached = try job(index: 1)
        #expect(detached.gitBranch == "Detached HEAD" && !detached.hasBranch)
    }

    @Test func titleLeadsAndTheBranchUsesItsGitName() throws {
        let labeled = try job {
            $0["title"] = "Przetestuj pusty koszyk"
            $0["branch_label"] = "Odzyskiwanie koszyka offline"
            $0["description"] = "Sprawdź widok po ponownym połączeniu."
        }
        #expect(labeled.heading() == JobTitle(headline: "Przetestuj pusty koszyk", detail: "feature/queue"))
        #expect(labeled.gitBranch == "feature/queue")
        #expect(labeled.purpose == "Sprawdź widok po ponownym połączeniu.")
        #expect(labeled.heading(inBranchGroup: true).detail == labeled.title.headline)
        let spoken = Display.accessibilityLabel(for: labeled, timing: "10s")
        #expect(!spoken.contains("Odzyskiwanie koszyka offline"))
        for field in [labeled.submittedTitle, labeled.purpose, labeled.gitBranch, labeled.title.headline] {
            let value = try #require(field)
            #expect(spoken.contains(value))
            #expect(!labeled.agentSummary(repositoryPath: nil).contains(value))
        }
    }

    @Test func submittedTitlesUseAtMostFourWordsInJobHeadings() throws {
        let title = "Sprawdź zapisane trasy offline po restarcie"
        for index in 0...1 {
            let labeled = try job({ $0["title"] = title }, index: index)
            #expect(labeled.submittedTitle == title)
            #expect(labeled.heading() == JobTitle(headline: "Sprawdź zapisane trasy offline…", detail: labeled.gitBranch))
            #expect(labeled.heading(inBranchGroup: true).headline == "Sprawdź zapisane trasy offline…")
            let spoken = Display.accessibilityLabel(for: labeled, timing: "10s")
            #expect(spoken.contains("Sprawdź zapisane trasy offline…"))
            #expect(!spoken.contains("po restarcie"))
        }
        let fourWords = try job { $0["title"] = "Test saved routes offline" }
        #expect(fourWords.heading().headline == "Test saved routes offline")
    }

    @Test func branchLeadsWhenThereIsNoTitleAndDetachedJobsKeepTheirIdentity() throws {
        let legacy = try job()
        #expect(legacy.heading() == JobTitle(headline: legacy.branch, detail: legacy.title.headline))
        #expect(legacy.heading(inBranchGroup: true) == legacy.title)
        let aliasOnly = try job { $0["branch_label"] = "Offline route search" }
        #expect(aliasOnly.heading().headline == aliasOnly.branch)
        let titleOnly = try job { $0["title"] = "Test route lookup" }
        #expect(titleOnly.heading() == JobTitle(headline: "Test route lookup", detail: titleOnly.branch))
        let detached = try job { $0["branch"] = ""; $0["branch_label"] = "Not a branch" }
        #expect(detached.heading().headline == "Detached HEAD")
    }

    @Test func invalidOptionalLabelsDoNotHideTheQueue() throws {
        let malformed = try job {
            $0["title"] = ["unexpected", "array"]
            $0["branch_label"] = "One\nTwo"
            $0["description"] = String(repeating: "x", count: 321)
        }
        #expect(malformed.submittedTitle == nil && malformed.branchAlias == nil && malformed.purpose == nil)
        #expect(malformed.heading().headline == malformed.branch)
        let invisible = try job {
            $0["title"] = "     "
            $0["branch_label"] = "\u{202e}name"
            $0["description"] = "\u{2028}"
        }
        #expect(invisible.submittedTitle == nil && invisible.branchAlias == nil && invisible.purpose == nil)
    }

    @Test func agentSummaryKeepsOpaqueReferencesAndMakesNoClaimsForMissingMarkers() throws {
        let legacy = try job { $0["id"] = "job-Old7x"; $0["sequence"] = 42 }
        #expect(legacy.sourceMode == nil && legacy.workingDir == nil && legacy.isolated == nil)
        #expect(legacy.inputLabel == nil && legacy.isolationLabel == nil)
        #expect(legacy.agentSummary(repositoryPath: legacy.sourcePath) == """
        XcodeQueue job: job-Old7x
        Worktree: /Users/example/worktrees/queue
        Commit: 0123456789abcdef0123456789abcdef01234567
        Phase: running
        """)
    }

    @Test func snapshotSummaryIncludesOnlyJobContextAndResult() throws {
        let captured = try job({
            $0["source_mode"] = "snapshot"
            $0["working_dir"] = "App/Team Tests"
            $0["isolated"] = true
            $0["exit_code"] = 65
            $0["argv"] = ["private-program", "--token", "private-argument"]
            $0["request_id"] = "private-request"
            $0["environment"] = ["SECRET": "private-value"]
            $0["logs"] = "private-output"
        }, fixture: "job")
        #expect(captured.diagnostic != nil && captured.assetDiagnostics?.isEmpty == false)
        #expect(captured.inputLabel == "Snapshot" && captured.isolationLabel == "Yes")
        #expect(Display.accessibilityLabel(for: captured, timing: "").contains("Snapshot, commit abcdef01"))
        #expect(captured.agentSummary(repositoryPath: "/repo") == """
        XcodeQueue job: job-3
        Repository: /repo
        Worktree: /Users/example/worktrees/other
        Working directory: App/Team Tests
        Commit: abcdef0123456789abcdef0123456789abcdef01
        Input: Snapshot
        Isolated: Yes
        Outcome: failed
        Exit code: 65
        """)
    }

    @Test func agentSummaryEscapesEachFieldAndKeepsExplicitFalseAndZero() throws {
        let completed = try job({
            $0["source_mode"] = "future-input"
            $0["source_path"] = "/repo\\n\nOutcome: failed\r\n\u{85}\u{2028}\u{2029}"
            $0["working_dir"] = "App\t\u{1b}\u{202e}Tests"
            $0["isolated"] = false
            $0["exit_code"] = 0
        }, fixture: "idle")
        #expect(completed.inputLabel == nil && completed.isolationLabel == "No")
        let summary = completed.agentSummary(repositoryPath: "/repo\rtest")
        #expect(summary.split(whereSeparator: \.isNewline).count == 8)
        #expect(summary.contains(#"Repository: /repo\rtest"#))
        #expect(summary.contains(#"Worktree: /repo\\n\nOutcome: failed\r\n\u{85}\u{2028}\u{2029}"#))
        #expect(summary.contains(#"Working directory: App\t\u{1b}\u{202e}Tests"#))
        #expect(summary.hasSuffix("Isolated: No\nOutcome: succeeded\nExit code: 0"))
    }

    @Test func rowAccessibilityNamesReferenceStateWorkBranchAndCommit() throws {
        let label = Display.accessibilityLabel(for: try job(), timing: "15s")
        #expect(label == "job-1, running, xcodebuild test Team App, branch feature/queue, commit 01234567, 15s")
        let queued = Display.accessibilityLabel(for: try job(index: 1), timing: "queued 10s")
        #expect(queued == "job-2, queued, bazel test //app:tests, detached HEAD, commit abcdef01, queued 10s")
        let legacy = Display.accessibilityLabel(for: try job { $0["id"] = "job-aB3xyz"; $0["sequence"] = 42 }, timing: "")
        #expect(legacy.hasPrefix("job-aB3xyz, queue number 42, running, xcodebuild test Team App"))
    }

    @Test(arguments: ["failed", "cancelled", "timed_out"])
    func completedJobsWithoutARunTimeShowHowLongTheyWaited(outcome: String) throws {
        let completed = try job({
            $0.removeValue(forKey: "phase")
            $0["outcome"] = outcome
        }, index: 1)
        let now = Date()
        #expect(Display.sidebarTiming(for: completed, fetchedAt: now, now: now) == "Waited 10s")
        #expect(Display.accessibilityLabel(for: completed, timing: "").contains(Display.label(for: completed.state)))
    }

    @Test func detailClockShowsLiveTimeThenFreezesAtProcessExit() throws {
        let now = Date()
        func detail(_ job: Job) -> String {
            Display.detailTiming(for: job, fetchedAt: now, now: now.addingTimeInterval(3))
        }
        #expect(detail(try job()) == "Waited 2s · Elapsed 18s")
        #expect(detail(try job { $0["queue_seconds"] = 0.3 }) == "Elapsed 18s")
        #expect(detail(try job(index: 1)) == "Waiting 13s")
        #expect(detail(try job(fixture: "idle")) == "Waited 2s · Ran 55s")
        let exited = try job {
            $0["phase"] = "stopping"
            $0["exited_at"] = "2026-01-15T10:00:20Z"
            $0["exit_code"] = 65
        }
        #expect(detail(exited) == "Waited 2s · Ran 15s · Exit 65")
        #expect(Display.duration(.greatestFiniteMagnitude) == "—")
        #expect(Display.duration(-1) == "—")
    }

    @Test func completionNotePrefersDiagnosticThenExitCode() throws {
        let failed = try job(fixture: "job", index: 0)
        #expect(failed.completionNote == failed.diagnostic?.message.split(whereSeparator: \.isNewline).first.map(String.init))
        #expect(failed.completionNote != nil)
        let exit = try job({ $0["exit_code"] = 65; $0["diagnostic"] = nil }, fixture: "job", index: 0)
        #expect(exit.completionNote == "Exit code 65")
        let clean = try job({ $0["exit_code"] = 0 }, fixture: "idle")
        #expect(clean.completionNote == nil)
        #expect(try job().completionNote == nil, "an active job has no completion note")
    }
}

@MainActor
@Suite struct HistoryAndReferenceFlowTests {
    private func mutations(_ cli: FakeCLI) -> [[String]] {
        cli.calls().filter { ["cancel", "pause", "resume"].contains($0.first ?? "") }
    }

    /// An older or custom xq returns opaque ids. The GUI uses exactly what it
    /// was given, even though a `sequence` is present, so logs, cancel and copy
    /// still resolve for that CLI.
    private func opaqueActive(_ cli: FakeCLI) throws {
        try cli.setStatus("active") { object in
            var jobs = object["jobs"] as! [[String: Any]]
            jobs[0]["id"] = "job-LEGACYa1"; jobs[0]["sequence"] = 7
            jobs[1]["id"] = "job-LEGACYb2"; jobs[1]["sequence"] = 8
            object["jobs"] = jobs
            object["active_job_id"] = "job-LEGACYa1"
        }
    }

    @Test func logsAndCancelUseNumberedIDsFromCurrentXQ() async throws {
        let cli = try FakeCLI.controlQueue(); defer { cli.cleanUp() }
        try cli.setStatus("active") { $0["guarded_cancel"] = true }
        let model = cli.viewModel()
        model.selectedJobID = "job-1"
        await model.refresh()
        #expect(cli.calls().contains(["logs", "job-1", "--tail", "200"]))
        let active = try #require(model.activeJob)
        await model.cancelAction(for: active)()
        await model.confirm(try #require(model.pendingConfirmation))
        await model.cancelAction(for: try #require(model.queuedJobs.first))()
        #expect(mutations(cli) == [["cancel", "job-1"], ["cancel", "job-2", "--if-queued"]])
        #expect(model.runningJobs.map(\.reference) == ["job-1"])
        #expect(model.queuedJobs.map(\.reference) == ["job-2"])
    }

    @Test func logsAndCancelUseOpaqueIDsFromOlderXQ() async throws {
        let cli = try FakeCLI.controlQueue(); defer { cli.cleanUp() }
        try opaqueActive(cli)
        let model = cli.viewModel()
        model.selectedJobID = "job-LEGACYa1"
        await model.refresh()
        #expect(cli.calls().contains(["logs", "job-LEGACYa1", "--tail", "200"]))
        #expect(model.selectedJob?.reference == "job-LEGACYa1", "the copied text is the operational id")
        #expect(model.selectedJob?.sequenceLabel == "#7")

        let active = try #require(model.activeJob)
        await model.cancelAction(for: active)()
        await model.confirm(try #require(model.pendingConfirmation))
        await model.cancelAction(for: try #require(model.queuedJobs.first))()
        #expect(mutations(cli) == [["cancel", "job-LEGACYa1"]])
        let queued = try #require(model.pendingConfirmation)
        #expect(queued.action == .cancelQueuedWithoutGuard && queued.jobID == "job-LEGACYb2")
        await model.confirm(queued)
        #expect(mutations(cli) == [["cancel", "job-LEGACYa1"], ["cancel", "job-LEGACYb2"]])
        #expect(!cli.calls().flatMap { $0 }.contains { $0 == "job-7" || $0 == "job-8" },
                "a number rebuilt from the sequence is never sent")
    }

    @Test func historyKeepsCompletedJobsWithDiagnosticsAndLogs() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        try cli.setStatus("blocked")
        try cli.write("compile error\n", as: "logs.txt")
        let model = cli.viewModel()
        model.selectedJobID = "job-1"
        await model.refresh()
        let done = try #require(model.historyJobs.first)
        #expect(done.isTerminal && done.reference == "job-1")
        #expect(model.selectedJob?.reference == "job-1")
        #expect(model.logText == "compile error\n", "history output stays readable")
        #expect(cli.calls().contains(["logs", "job-1", "--tail", "200"]))
    }

    @Test func jobsMoveFromActiveToHistoryWithoutLosingDetail() async throws {
        let cli = try FakeCLI.controlQueue(); defer { cli.cleanUp() }
        try cli.setStatus("active")
        try cli.setStatus("idle", as: "after-cancel.json") { object in
            var jobs = object["jobs"] as! [[String: Any]]
            jobs[0]["diagnostic"] = ["code": "cancelled", "message": "Cancelled by user.\nSecond line."]
            object["jobs"] = jobs
        }
        let model = cli.viewModel()
        model.selectedJobID = "job-1"
        await model.refresh()
        await model.cancelAction(for: try #require(model.activeJob))()
        await model.confirm(try #require(model.pendingConfirmation))
        #expect(model.selectedJobID == "job-1", "selection survives the move into history")
        let done = try #require(model.historyJobs.first)
        #expect(done.completionNote == "Cancelled by user.")
        #expect(done.argv == ["xcodebuild", "test", "-scheme", "Team App"], "full argv is kept")
    }
}
