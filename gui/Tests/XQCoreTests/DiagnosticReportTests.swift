import Foundation
import Testing
@testable import XQCore

private let blocked = """
    {"schema_version":1,"state_dir":"/Users/private","paused":false,"checkout_verified":false,
     "dispatch_state":"blocked","dispatch_held":true,"ready_to_edit":false,"maintenance_active":false,
     "queued_count":0,"builder":{"mode":"dedicated","health":"blocked","path":"/private/builder",
     "block_reason":{"code":"process_unverified","message":"private","hint":"private"}},
     "blocking_jobs":[{"job":"job-44","slot":"slot-1","outcome":"succeeded","exit_code":0,
     "diagnostic_code":"tool_activity_unverified","recheck_available":true,"recheck_token":"private"}],
     "diagnostics":[{"code":"process_unverified","message":"private"}]}
    """

private let observed = """
    {"schema_version":1,"job":"job-44","slot":"slot-1","platform":"darwin/arm64/25",
     "block":"tool_activity_unverified","at_exit":"marked_non_java","log_survivors":["SWBBuildService"],
     "observation":"no_live_candidates","bazel_client_recorded":true,"launch_matches":true,
     "group_members":0,"marked":0,"unknown":0,"output_base":"later_or_stale_client",
     "client_record_issue":"after_exit","client_record_offset_ms":2048,"unknown_field":"/private/path"}
    """

private let agents = """
    {"schema_version":1,"helper":"/private/helper","clients":[
     {"target":"claude","state":"missing","paths":["private"]},
     {"target":"codex","state":"update","detail":"private"},
     {"target":"opencode","state":"installed","worktree":{"preview_token":"private"}}]}
    """

private func result(_ text: String, exit: Int32 = 0, cut: Bool = false, timeout: Bool = false) -> CommandResult {
    CommandResult(exitCode: exit, stdout: Data(text.utf8), stderr: Data("private error".utf8),
                  truncated: cut, timedOut: timeout)
}

/// Fail unexpected requests, including accidental probes, full logs or mutations.
private actor ReportRunner: CommandRunning {
    var doctor: [CommandResult]
    let observation: CommandResult
    let version: String
    let status: Data?
    private(set) var calls: [[String]] = []
    private var hold: Bool
    private var held: CheckedContinuation<Void, Never>?
    private var waiting: CheckedContinuation<Void, Never>?

    init(doctor: [CommandResult] = [result(blocked, exit: 1)], observation: CommandResult = result(observed),
         version: String = "xq 2026.12.16 (123456abcdef)\n", status: Data? = nil, hold: Bool = false) {
        self.doctor = doctor
        self.observation = observation
        self.version = version
        self.status = status
        self.hold = hold
    }

    func waitForDoctor() async {
        if held == nil { await withCheckedContinuation { waiting = $0 } }
    }

    func release() {
        held?.resume()
        held = nil
    }

    func run(executable: URL, arguments: [String], workingDirectory: URL,
             timeout: TimeInterval) async throws -> CommandResult {
        calls.append(arguments)
        switch arguments {
        case ["--version"]: return result(version)
        case ["agents", "--json"]: return result(agents)
        case ["doctor", "--json"]:
            if hold {
                hold = false
                await withCheckedContinuation {
                    held = $0
                    waiting?.resume()
                    waiting = nil
                }
            }
            return doctor.count > 1 ? doctor.removeFirst() : doctor[0]
        case ["doctor", "--bazel", "job-44", "--json"]:
            return observation
        case ["doctor", "--bazel", "job-45", "--json"]:
            return result(observed.replacingOccurrences(of: "job-44", with: "job-45")
                .replacingOccurrences(of: "slot-1", with: "slot-2"))
        case ["status", "--json"]:
            return status.map { CommandResult(exitCode: 0, stdout: $0, stderr: Data(), truncated: false, timedOut: false) }
                ?? result("private", exit: 1)
        case ["logs", "job-1", "--tail", "200"]: return result("private log")
        default:
            Issue.record("Unexpected diagnostic command \(arguments)")
            throw CancellationError()
        }
    }
}

private typealias Object = [String: Any]

private func decode(_ text: String) throws -> Object {
    for excluded in ["private", "Users/", "example", "Team App", "feature/queue", "0123456789abcdef",
                     "token", "state_dir", "source_path", "argv", "command_line", "message", "hint"] {
        #expect(!text.contains(excluded))
    }
    return try #require(JSONSerialization.jsonObject(with: Data(text.utf8)) as? Object)
}

@MainActor
@Suite struct DiagnosticReportTests {
    @Test func blockedSuccessfulJobIsFoundEvenWithAnotherJobSelected() async throws {
        let cli = try FakeCLI.controlQueue(); defer { cli.cleanUp() }
        let runner = ReportRunner(status: try cli.fixture("active"))
        let model = QueueViewModel(settings: cli.settings, runner: { runner })
        await model.poll()
        let previous = model.snapshot
        #expect(model.selectedJobID == "job-1")
        let terminal = TerminalCommandStatus(command: .conflict("/private/bin"),
            path: .blocked(file: "private", reason: "private"), wasInstalled: false,
            otherCommand: "/private/xq", startupIssue: "private")
        let object = try decode(await model.diagnosticReport(terminal: terminal))
        #expect(model.snapshot == previous)
        #expect(model.logText == "private log")
        #expect(object["report_version"] as? Int == 1)
        #expect(object["cli_version"] as? String == "2026.12.16 (123456abcdef)")
        #expect((object["agents"] as? Object)?["opencode"] as? String == "installed")
        #expect((object["terminal"] as? Object)?["path"] as? String == "blocked")
        let window = try #require(object["window"] as? Object)
        #expect((window["selected"] as? Object)?["job"] as? String == "job-1")
        #expect(window["queued_count"] as? Int == 1)
        #expect(window["ready_to_edit"] as? Bool == false)
        let queue = try #require(object["queue"] as? Object)
        #expect(queue["queued_count"] as? Int == 0)
        let owner = try #require((queue["blocking_jobs"] as? [Object])?.first)
        #expect(owner["job"] as? String == "job-44")
        #expect(owner["outcome"] as? String == "succeeded")
        #expect(owner["exit_code"] as? Int == 0)
        #expect(owner["recheck_available"] as? Bool == true)
        let observation = try #require((object["processes"] as? [Object])?.first?["bazel"] as? Object)
        #expect(observation["at_exit"] as? String == "marked_non_java")
        #expect(observation["log_survivors"] as? [String] == ["SWBBuildService"])
        #expect(observation["observation"] as? String == "no_live_candidates")
        #expect(observation["output_base"] as? String == "later_or_stale_client")
        #expect(observation["client_record_issue"] as? String == "after_exit")
        #expect(observation["client_record_offset_ms"] as? Int == 2048)
        #expect(await runner.calls.filter { $0.first == "doctor" } == [
            ["doctor", "--json"], ["doctor", "--bazel", "job-44", "--json"], ["doctor", "--json"]
        ])
    }

    @Test func workerEvidenceInCopiedReportIsRestrictedToKnownLabels() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        for value in ["base_identity", "server_identity", "not_recorded", "incomplete", "/private/worker"] {
            let json = observed.replacingOccurrences(of: #""output_base":"later_or_stale_client""#,
                with: #""output_base":"retired_records_match","worker_record":"\#(value)","server_pid":12345"#)
            let runner = ReportRunner(observation: result(json))
            let model = QueueViewModel(settings: cli.settings, runner: { runner })
            let object = try decode(await model.diagnosticReport())
            let reports = try #require(object["processes"] as? [Object])
            let bazel = try #require(reports.first?["bazel"] as? Object)
            #expect(bazel["worker_record"] as? String == (value.hasPrefix("/") ? "unknown" : value))
            #expect(bazel["output_base"] as? String == "retired_records_match")
            #expect(bazel["client_record_issue"] as? String == "after_exit")
            #expect(bazel["server_pid"] == nil)
        }
    }

    @Test func bothSlotsAreInspectedAndBoundToTheRightJob() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        var pool = try #require(JSONSerialization.jsonObject(with: Data(blocked.utf8)) as? Object)
        pool["schema_version"] = 2
        pool["builder"] = ["mode": "dedicated_pool", "health": "blocked"]
        pool["builders"] = [1, 2].map { i in
            ["id": "slot-\(i)", "path": "/private/slot-\(i)", "health": "blocked", "checkout_verified": false] as Object
        }
        pool["blocking_jobs"] = [1, 2].map { i in
            ["slot": "slot-\(i)", "job": "job-\(43 + i)", "outcome": "succeeded", "exit_code": 0,
             "diagnostic_code": "tool_activity_unverified", "recheck_available": true] as Object
        }
        let runner = ReportRunner(doctor: [result(String(decoding: try JSONSerialization.data(withJSONObject: pool),
                                                         as: UTF8.self), exit: 1)])
        let model = QueueViewModel(settings: cli.settings, runner: { runner })
        let object = try decode(await model.diagnosticReport())
        let reports = try #require(object["processes"] as? [Object])
        #expect(reports.compactMap { $0["job"] as? String } == ["job-44", "job-45"])
        #expect(reports.compactMap { ($0["bazel"] as? Object)?["slot"] as? String } == ["slot-1", "slot-2"])
    }

    @Test func olderDoctorCanConfirmSelectedJobWithoutGuessingFromMessageText() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        let status = String(decoding: try cli.fixture("blocked"), as: UTF8.self)
            .replacingOccurrences(of: "job-1", with: "job-44")
            .replacingOccurrences(of: "cancelled", with: "succeeded")
        let old = """
            {"schema_version":1,"ready_to_edit":false,"maintenance_active":false,
             "builder":{"mode":"dedicated","health":"blocked","block_reason":
               {"code":"process_unverified","message":"private job-999"}},
             "diagnostics":[]}
            """
        let runner = ReportRunner(doctor: [result(old, exit: 1)], status: Data(status.utf8))
        let model = QueueViewModel(settings: cli.settings, runner: { runner })
        await model.poll()
        let unselected = try decode(await model.diagnosticReport())
        #expect((unselected["processes"] as? [Object])?.count == 0)
        model.selectedJobID = "job-44"
        let selected = try decode(await model.diagnosticReport())
        #expect((selected["processes"] as? [Object])?.first?["bazel"] != nil)
        #expect(await runner.calls.filter { $0.contains("--bazel") }.count == 1)
    }

    @Test func unexpectedCLITextAndUnknownCodesStayLocal() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        let live = observed.replacingOccurrences(of: #"["SWBBuildService"]"#, with: #"["private","java"]"#)
            .replacingOccurrences(of: #""unknown_field":"/private/path""#, with: """
                "candidates":[{"source":"job_marker","kind":"java","started":"during_job",
                "check":"private","exit_log_match":true,"server_child":true,"pid":67890,"args":"private"}]
                """)
        let runner = ReportRunner(observation: result(live), version: "xq 2026.12.16 (123456abcdef)\n/private")
        let model = QueueViewModel(settings: cli.settings, runner: { runner })
        let text = try await model.diagnosticReport()
        let object = try decode(text)
        #expect(object["cli_version"] as? String == "unknown")
        #expect(!text.contains("67890"))
        let report = try #require((object["processes"] as? [Object])?.first?["bazel"] as? Object)
        #expect(report["log_survivors"] as? [String] == ["unknown", "java"])
        let candidate = try #require((report["candidates"] as? [Object])?.first)
        #expect(candidate["check"] as? String == "unknown")
        #expect(candidate["server_child"] as? Bool == true)
    }

    @Test func changedBlockInvalidatesProcessEvidence() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        let runner = ReportRunner(doctor: [result(blocked), result(blocked.replacingOccurrences(of: "job-44", with: "job-45"))])
        let model = QueueViewModel(settings: cli.settings, runner: { runner })
        let text = try await model.diagnosticReport()
        let object = try decode(text)
        #expect(object["queue_error"] as? String == "queue_changed_during_report")
        #expect(text.contains("job-45"))
        #expect(!text.contains("job-44"))
        #expect(!text.contains("SWBBuildService"))
    }

    @Test func nonEligibleJobAndInvalidJobNumbersDoNotTriggerProcessInspection() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        for reference in ["job-44", "job-0", "job-44/private", "job-0007", "--probe-idle", "job-18446744073709551616"] {
            var input = blocked.replacingOccurrences(of: "job-44", with: reference)
            if reference == "job-44" { input = input.replacingOccurrences(of: "true", with: "false") }
            let runner = ReportRunner(doctor: [result(input, exit: 1)])
            let model = QueueViewModel(settings: cli.settings, runner: { runner })
            let object = try decode(await model.diagnosticReport())
            #expect((object["queue"] != nil) == (reference == "job-44"))
            #expect(await runner.calls.filter { $0.first == "doctor" }.count == 1)
        }
    }

    @Test func partialAndUnsupportedResponsesAreStillPasteable() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        for (input, issue) in [(result("private", exit: 2), "exit_2"), (result(blocked, cut: true), "unreadable_report"),
                               (result(blocked, timeout: true), "timed_out"), (result("private"), "unreadable_report"),
                               (result(blocked.replacingOccurrences(of: "version\":1", with: "version\":72")),
                                "unsupported_schema_72")] {
            let runner = ReportRunner(doctor: [input])
            let model = QueueViewModel(settings: cli.settings, runner: { runner })
            let object = try decode(await model.diagnosticReport())
            #expect(object["queue_error"] as? String == issue)
            #expect(object["queue"] == nil)
        }
        let missing = QueueViewModel(settings: GUISettings(cliPath: "/private/nonexistent", repositoryPath: cli.repository.path))
        let object = try decode(await missing.diagnosticReport())
        #expect(object["queue_error"] as? String == "executable_unavailable")
    }

    @Test func processReadFailureKeepsTheQueueAndOmitsRawErrors() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        for observation in [result("private", exit: 1), result(observed, cut: true),
                            result(observed.replacingOccurrences(of: "slot-1", with: "slot-2")),
                            result(observed.replacingOccurrences(of: "job-44", with: "job-45"))] {
            let runner = ReportRunner(observation: observation)
            let model = QueueViewModel(settings: cli.settings, runner: { runner })
            let object = try decode(await model.diagnosticReport())
            #expect(object["queue"] != nil)
            let item = try #require((object["processes"] as? [Object])?.first)
            #expect(item["error"] != nil && item["bazel"] == nil)
        }
    }

    @Test func switchingAwayAndBackOrClosingDoesNotPublishLateResults() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        for cancel in [false, true] {
            let runner = ReportRunner(hold: true)
            let model = QueueViewModel(settings: cli.settings, runner: { runner })
            let task = Task { try await model.diagnosticReport() }
            await runner.waitForDoctor()
            if cancel {
                task.cancel()
            } else {
                model.updateSettings(GUISettings())
                model.updateSettings(cli.settings)
            }
            await runner.release()
            do {
                _ = try await task.value
                Issue.record("Published a superseded report")
            } catch is CancellationError {
                #expect(cancel)
            } catch {
                #expect(!cancel && error as? XQError == .worktreeChanged)
            }
        }
    }
}
