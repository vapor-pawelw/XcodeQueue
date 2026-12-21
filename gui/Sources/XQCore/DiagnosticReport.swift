import Foundation

/// A pasteable report is a separate projection. Never encode a Job,
/// Diagnostic, CLI result or settings object directly, even for a bundled xq.
struct DiagnosticReport: Encodable, Sendable {
    let product = "XcodeQueue"
    let reportVersion = 1
    let appVersion: String
    let macOS: String
    let architecture: String
    let cliSource: String
    let cliFallback: Bool
    var cliVersion = "unavailable"
    var terminal: Terminal?
    var agents: [String: String]?
    let window: WindowState
    var queue: Doctor?
    var queueError: String?
    var processes: [ProcessReport] = []

    struct Terminal: Encodable, Sendable {
        let command: String
        let path: String
        let otherCommand: Bool
        let startupIssue: Bool

        init(_ status: TerminalCommandStatus) {
            command = switch status.command {
            case .sourceUnavailable: "source_unavailable"
            case .notInstalled: "not_installed"
            case .current: "current"
            case .outdated: "outdated"
            case .missing: "missing"
            case .conflict: "conflict"
            }
            path = switch status.path {
            case .configured: status.needsPathCheck ? "unverified" : "configured"
            case .notConfigured: "not_configured"
            case .blocked: "blocked"
            case .unsupportedShell: "unsupported_shell"
            }
            otherCommand = status.otherCommand != nil
            startupIssue = status.startupIssue != nil
        }
    }

    /// Keep the user's view distinct from the fresh CLI read. The window
    /// might be disconnected or show a different job from the blocked one.
    struct WindowState: Encodable, Sendable {
        let status: String
        let snapshotAgeSeconds: Int?
        let builderHealth: Label?
        let paused: Bool?
        let readyToEdit: Bool?
        let refreshing: Bool
        let historyOmitted: UInt?
        let activeCount: Int?
        let queuedCount: Int?
        let selected: Selection?
        let actionInFlight: Bool
        let actionFailed: Bool
        let logTailLines: Int
        let logReadFailed: Bool

        @MainActor init(_ model: QueueViewModel, now: Date) {
            status = model.connectionError.map(DiagnosticReport.issue) ?? (model.snapshot == nil ? "loading" : "connected")
            snapshotAgeSeconds = model.lastSuccessfulRefresh.map { max(0, Int(now.timeIntervalSince($0))) }
            builderHealth = model.status.map { Label($0.builder.health.rawValue) }
            paused = model.status?.paused
            readyToEdit = model.editSafety?.isSafeToEdit
            refreshing = model.isRefreshing
            historyOmitted = model.status?.omittedHistory
            activeCount = model.status?.activeJobIds?.count ?? model.status.map { $0.activeJobId == nil ? 0 : 1 }
            queuedCount = model.status.map { $0.jobs.lazy.filter { $0.phase == .queued }.count }
            selected = model.selectedJob.map(Selection.init)
            actionInFlight = model.actionInFlight
            actionFailed = model.actionError != nil
            logTailLines = model.logTail
            logReadFailed = model.logError != nil
        }
    }

    struct Selection: Encodable, Sendable {
        let job: JobNumber?
        let phase: Label?
        let outcome: Label?
        let exitCode: Int?
        let diagnosticCode: Label?
        let sourceMode: Label?
        let isolated: Bool?
        let queueSeconds: Double
        let runSeconds: Double?

        init(_ value: Job) {
            job = JobNumber(value.id)
            phase = value.phase.map { Label($0.rawValue) }
            outcome = value.outcome.map { Label($0.rawValue) }
            exitCode = value.exitCode
            diagnosticCode = value.diagnostic.map { Label($0.code) }
            sourceMode = value.sourceMode.map(Label.init)
            isolated = value.isolated
            queueSeconds = value.queueSeconds
            runSeconds = value.runSeconds
        }
    }

    @MainActor init(model: QueueViewModel, terminal: TerminalCommandStatus?, now: Date) {
        window = WindowState(model, now: now)
        appVersion = Self.version(Bundle.main.object(forInfoDictionaryKey: "XQVersion") as? String ?? "dev")
        let version = ProcessInfo.processInfo.operatingSystemVersion
        macOS = "\(version.majorVersion).\(version.minorVersion).\(version.patchVersion)"
        #if arch(arm64)
        architecture = "arm64"
        #elseif arch(x86_64)
        architecture = "x86_64"
        #else
        architecture = "other"
        #endif
        cliSource = switch model.settings.cliSource {
        case .bundled: "bundled"
        case .custom: "custom"
        case .launchOverride: "launch_override"
        case .conventional: "conventional"
        case .none: "none"
        }
        cliFallback = model.settings.cliNotice != nil
        self.terminal = terminal.map(Terminal.init)
    }

    // Only the app packager's date + revision or development stamp may
    // be copied. An arbitrary --version banner can contain local paths.
    static func version(_ raw: String) -> String {
        guard raw.utf8.count <= 64,
              raw.wholeMatch(of: /(?:dev|[0-9]{4}\.[0-9]{1,2}\.[0-9]{1,2})(?: \([0-9a-f]{12}\))?/) != nil else {
            return "unknown"
        }
        return raw
    }

    static func issue(_ error: Error) -> String {
        guard let error = error as? XQError else { return "unavailable" }
        switch error {
        case .notConfigured: return "not_configured"
        case .executableUnavailable: return "executable_unavailable"
        case .repositoryUnavailable: return "repository_unavailable"
        case .worktreeChanged: return "worktree_changed"
        case .launchFailed: return "launch_failed"
        case .timedOut: return "timed_out"
        case .commandFailed(_, let code, _): return error.isUnregisteredRepository ? "unregistered" : "exit_\(code)"
        case .unsupportedSchema(let version): return "unsupported_schema_\(version)"
        case .malformedOutput: return "unreadable_report"
        case .invalidJobID: return "invalid_job_id"
        }
    }

    #if compiler(>=6.2)
    @concurrent
    #endif
    func collect(settings: GUISettings, snapshot: QueueSnapshot?, runner: any CommandRunning) async throws -> String {
        var report = self
        do {
            var client = try settings.makeClient(runner: runner)
            client.timeout = 10
            let original = SetupWorktree(settings.repositoryPath)
            if let expected = snapshot?.dispatchWorktree {
                client = try await client.forDispatch(in: expected)
            } else if let expected = snapshot?.controlWorktree {
                client = try client.forControl(in: expected)
            }
            try Task.checkCancellation()
            let reader = XQClient(executable: client.executable, repository: client.repository, runner: runner, timeout: 4)
            async let version = reader.reportVersion()
            async let agents = reader.reportAgents()
            do {
                try await report.collectQueue(client)
            } catch {
                report.queueError = Self.issue(error)
            }
            report.cliVersion = await version
            report.agents = await agents
            try Task.checkCancellation()
            if let expected = snapshot?.dispatchWorktree, await DispatchWorktree.resolve(original) != expected {
                throw XQError.worktreeChanged
            }
            guard SetupWorktree(settings.repositoryPath) == original else { throw XQError.worktreeChanged }
        } catch {
            report.queue = nil
            report.processes = []
            report.queueError = Self.issue(error)
        }
        try Task.checkCancellation()
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.sortedKeys, .prettyPrinted, .withoutEscapingSlashes]
        encoder.keyEncodingStrategy = .convertToSnakeCase
        return String(decoding: try encoder.encode(report), as: UTF8.self)
    }

    private mutating func collectQueue(_ client: XQClient) async throws {
        let initial = try await client.reportDoctor()
        queue = initial
        var targets = (initial.blockingJobs ?? []).filter(\.recheckAvailable)
        // Older versions cannot name the lease in doctor. A selected job
        // is only a query candidate. The CLI must confirm the current block.
        if initial.queuedCount == nil, initial.blockingJobs == nil,
           initial.builder?.blockReason?.code.value == "process_unverified",
           let selection = window.selected, let job = selection.job {
            targets = [BlockingJob(slot: nil, job: job, outcome: selection.outcome, exitCode: selection.exitCode,
                                   diagnosticCode: selection.diagnosticCode, recheckAvailable: true)]
        }
        guard !targets.isEmpty else { return }
        var observations: [ProcessReport] = []
        for target in targets.prefix(2) {
            try Task.checkCancellation()
            do {
                let report: Bazel = try await client.reportData(.bazelReport(target.job.value))
                guard report.schemaVersion == 1, report.job == target.job,
                      (report.candidates?.count ?? 0) <= 16, (report.logSurvivors?.count ?? 0) <= 5,
                      target.slot == nil || target.slot == report.slot,
                      target.diagnosticCode == nil || target.diagnosticCode == report.block else {
                    throw XQError.malformedOutput(command: "doctor", detail: "unmatched observation")
                }
                observations.append(ProcessReport(job: target.job, bazel: report))
            } catch {
                observations.append(ProcessReport(job: target.job, error: Self.issue(error)))
            }
        }
        // Each --bazel read checks its own lease. Do not mix it with an
        // earlier queue summary if a different job now holds the slot.
        let final = try await client.reportDoctor()
        queue = final
        guard initial.blockingJobs == final.blockingJobs, initial.builder == final.builder,
              initial.builders == final.builders, initial.schemaVersion == final.schemaVersion else {
            queueError = "queue_changed_during_report"
            return
        }
        processes = observations
    }
}

private extension XQClient {
    func reportDoctor() async throws -> DiagnosticReport.Doctor {
        let doctor: DiagnosticReport.Doctor = try await reportData(.doctor)
        guard supportedStatusSchemaVersions.contains(doctor.schemaVersion) else {
            throw XQError.unsupportedSchema(found: doctor.schemaVersion)
        }
        guard (doctor.blockingJobs?.count ?? 0) <= 2, (doctor.builders?.count ?? 0) <= 2,
              (doctor.activeJobIds?.count ?? 0) <= 2, doctor.diagnostics.count <= 16 else {
            throw XQError.malformedOutput(command: "doctor", detail: "oversized report")
        }
        return doctor
    }

    func reportVersion() async -> String {
        guard let result = try? await execute(.version), !result.truncated, result.stdout.count <= 80,
              result.stdoutString.hasPrefix("xq ") else { return "unavailable" }
        return DiagnosticReport.version(String(result.stdoutString.dropFirst(3)).trimmingCharacters(in: .newlines))
    }

    func reportAgents() async -> [String: String]? {
        guard let response = try? await execute(.agentStatus),
              let report = try? AgentFileReport.decode(response) else { return nil }
        var result: [String: String] = [:]
        for client in report.clients { result[client.target.rawValue] = client.state.rawValue }
        return result
    }

    func reportData<T: Decodable>(_ command: XQCommand) async throws -> T {
        try Task.checkCancellation()
        let result = try await execute(command)
        guard !result.truncated, result.stdout.count <= 512 * 1024,
              let value = try? XQDecoding.decoder().decode(T.self, from: result.stdout) else {
            throw XQError.malformedOutput(command: "doctor", detail: "invalid or incomplete response")
        }
        return value
    }
}
