import Foundation
import Testing
@testable import XQCore

/// Suspend one CLI response so a change of settings or a dismissal can run
/// deterministically on the main actor while xq is still working.
private actor CleanupRunner: CommandRunning {
    enum Stage { case preview, apply }
    enum Reply: CaseIterable, Sendable {
        case success, partial, refused

        var result: CommandResult {
            switch self {
            case .success:
                CleanupRunner.output(#"{"schema_version":1,"applied":true,"estimated_bytes":4,"entries":[{"path":"/output","bytes":4,"kind":"artifact"}],"failures":[]}"#)
            case .partial:
                CleanupRunner.output(#"{"schema_version":1,"applied":true,"estimated_bytes":4,"entries":[{"path":"/output","bytes":4,"kind":"artifact"}],"failures":[{"path":"/output","message":"in use"}]}"#,
                                     error: "xq clean: in use")
            case .refused:
                CleanupRunner.output("", error: "xq clean: preview changed")
            }
        }
    }

    static func output(_ text: String, error: String = "") -> CommandResult {
        CommandResult(exitCode: error.isEmpty ? 0 : 1, stdout: Data(text.utf8), stderr: Data(error.utf8),
                      truncated: false, timedOut: false)
    }

    static let preview = output(#"{"schema_version":1,"applied":false,"estimated_bytes":4,"entries":[{"path":"/output","bytes":4,"kind":"artifact"}],"failures":[],"preview_token":"shown"}"#)
    static let idle = output(#"{"schema_version":1,"paused":true,"builder":{"mode":"dedicated","path":"/builder","health":"healthy"},"ready_to_edit":true,"jobs":[]}"#)
    private var hold: Stage?
    private let apply: CommandResult
    private var started: CheckedContinuation<Void, Never>?
    private var pending: CheckedContinuation<Void, Never>?
    private(set) var statusCount = 0
    private(set) var applies: [[String]] = []
    private(set) var applyDirectory: URL?

    init(hold: Stage? = nil, apply: CommandResult = Reply.success.result) {
        self.hold = hold
        self.apply = apply
    }

    func run(executable: URL, arguments: [String], workingDirectory: URL, timeout: TimeInterval) async throws -> CommandResult {
        if arguments == ["status", "--json"] {
            statusCount += 1
            return Self.idle
        }
        let stage: Stage = arguments.contains("--apply") ? .apply : .preview
        if stage == .apply {
            applies.append(arguments)
            applyDirectory = workingDirectory
        }
        if hold == stage {
            hold = nil
            await withCheckedContinuation { continuation in
                pending = continuation
                started?.resume()
                started = nil
            }
        }
        return stage == .apply ? apply : Self.preview
    }

    func waitForRequest() async {
        if pending == nil { await withCheckedContinuation { started = $0 } }
    }

    func finish() {
        pending?.resume()
        pending = nil
    }
}

@MainActor
@Suite struct GuardedCleanupTests {
    enum Change: CaseIterable { case repository, executable, roundTrip, dismiss }

    private func invalidate(_ model: QueueViewModel, change: Change, other: FakeCLI) async {
        let original = model.settings
        var settings = original
        switch change {
        case .repository: settings.repositoryPath = other.repository.path
        case .executable: settings.cliPath = other.executable.path
        case .roundTrip:
            model.updateSettings(other.settings)
            settings = original
        case .dismiss:
            model.dismissCleanup()
            return
        }
        model.updateSettings(settings)
        // Let the settings change's own status read complete.
        await model.refresh()
        await Task.yield()
    }

    @Test(arguments: Change.allCases)
    func latePreviewCannotAuthorizeCleanup(_ change: Change) async throws {
        let a = try FakeCLI(); defer { a.cleanUp() }
        let b = try FakeCLI(); defer { b.cleanUp() }
        let runner = CleanupRunner(hold: .preview)
        let model = QueueViewModel(settings: a.settings, runner: { runner })
        await model.refresh()
        let task = Task { await model.previewCleanup() }
        await runner.waitForRequest()
        let old = model.cleanupSessionID
        await invalidate(model, change: change, other: b)
        await runner.finish()
        await task.value
        #expect(model.cleanup == .idle)
        await model.confirmCleanup(model.cleanupSessionID)
        await model.previewCleanup()
        await model.confirmCleanup(old)
        #expect(await runner.applies.isEmpty)
    }

    @Test(arguments: Change.allCases, CleanupRunner.Reply.allCases)
    fileprivate func lateApplyDoesNotReopenOrRefresh(_ change: Change, _ reply: CleanupRunner.Reply) async throws {
        let a = try FakeCLI(); defer { a.cleanUp() }
        let b = try FakeCLI(); defer { b.cleanUp() }
        let runner = CleanupRunner(hold: .apply, apply: reply.result)
        let model = QueueViewModel(settings: a.settings, runner: { runner })
        await model.refresh()
        await model.previewCleanup()
        let session = model.cleanupSessionID
        let task = Task { await model.confirmCleanup(session) }
        await runner.waitForRequest()
        await model.confirmCleanup(session) // A second click cannot submit again.
        await invalidate(model, change: change, other: b)
        let statusReads = await runner.statusCount
        await runner.finish()
        await task.value
        #expect(model.cleanup == .idle)
        #expect(await runner.statusCount == statusReads)
        #expect(await runner.applyDirectory?.path == a.repository.path)
        #expect(await runner.applies == [["clean", "--apply", "--if-preview", "shown", "--json"]])
    }

    @Test(arguments: CleanupRunner.Reply.allCases)
    fileprivate func applyShowsReportOrRefusalAndRefreshes(_ reply: CleanupRunner.Reply) async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        let runner = CleanupRunner(apply: reply.result)
        let model = QueueViewModel(settings: cli.settings, runner: { runner })
        await model.refresh()
        await model.previewCleanup()
        await model.confirmCleanup(model.cleanupSessionID)
        #expect(await runner.statusCount == 2)
        #expect(await runner.applies.count == 1)
        switch (reply, model.cleanup) {
        case (.success, .finished(let report)):
            #expect(report.applied == true && report.failures.isEmpty && report.applyDiagnostic == nil)
        case (.partial, .finished(let report)):
            #expect(report.applied == true && report.failures.map(\.message) == ["in use"])
            #expect(report.applyDiagnostic == "xq clean: in use")
        case (.refused, .failed(let reason)):
            #expect(reason.contains("preview changed"))
        default: Issue.record("Unexpected \(reply) result \(model.cleanup)")
        }
    }

    @Test func legacyPreviewIsReadOnly() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        try cli.write(CleanupRunner.idle.stdoutString, as: "status.json")
        try cli.write(#"{"estimated_bytes":4,"entries":[{"path":"/output"}]}"#, as: "clean-preview.json")
        let model = cli.viewModel()
        await model.refresh()
        await model.previewCleanup()
        guard case .preview(let report) = model.cleanup else { Issue.record("\(model.cleanup)"); return }
        #expect(report.entries.map(\.path) == ["/output"])
        let reason = try #require(model.cleanupApplyUnavailableReason)
        #expect(reason.contains("read-only") && reason.contains("Update xq") && reason.contains("new preview"))
        await model.confirmCleanup(model.cleanupSessionID)
        #expect(model.cleanup == .preview(report))
        #expect(!cli.calls().contains { $0.contains("--apply") })
    }

    @Test(arguments: [
        #"{"schema_version":1,"applied":false,"entries":[],"preview_token":"shown"}"#,
        #"{"schema_version":1,"applied":false,"entries":[{"path":"/output"}],"preview_token":"--apply"}"#,
        #"{"schema_version":1,"applied":false,"entries":[{"path":"/output"}],"preview_token":" "}"#,
        #"{"schema_version":1,"applied":true,"entries":[{"path":"/output"}],"preview_token":"shown"}"#,
        #"{"schema_version":1,"applied":false,"entries":[{"path":"/output"},{"path":"/output"}],"preview_token":"shown"}"#,
        #"{"entries":[{"path":"/first","bytes":9223372036854775807},{"path":"/last","bytes":1}]}"#,
    ])
    func emptyOrInvalidPreviewCannotBeApplied(_ json: String) async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        try cli.write(CleanupRunner.idle.stdoutString, as: "status.json")
        try cli.write(json, as: "clean-preview.json")
        let model = cli.viewModel()
        await model.refresh()
        await model.previewCleanup()
        #expect(model.cleanupApplyUnavailableReason != nil)
        await model.confirmCleanup(model.cleanupSessionID)
        #expect(!cli.calls().contains { $0.contains("--apply") })
    }

    @Test func unexpectedSuccessReportIsFlagged() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        let runner = CleanupRunner(apply: CleanupRunner.output(
            #"{"schema_version":1,"applied":true,"estimated_bytes":0,"entries":[],"failures":[]}"#))
        let model = QueueViewModel(settings: cli.settings, runner: { runner })
        await model.refresh()
        await model.previewCleanup()
        await model.confirmCleanup(model.cleanupSessionID)
        guard case .failed(let reason) = model.cleanup else { Issue.record("\(model.cleanup)"); return }
        #expect(reason.contains("differs from the preview"))
    }

    @Test func applyCannotTreatMalformedReportsAsSuccess() async throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        for result in [
            CleanupRunner.preview,
            CleanupRunner.output(CleanupRunner.Reply.success.result.stdoutString, error: "lease release failed"),
            CleanupRunner.output(#"{"schema_version":1,"applied":false,"failures":[{"path":"/x","message":"bad"}]}"#, error: "refused"),
        ] {
            let runner = CleanupRunner(apply: result)
            let client = try cli.settings.makeClient(runner: runner)
            await #expect(throws: XQError.self) { _ = try await client.cleanApply(ifPreview: "shown") }
        }
    }
}
