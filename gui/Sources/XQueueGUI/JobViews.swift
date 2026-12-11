import SwiftUI
import XQCore

struct JobSidebar: View {
    @Bindable var model: QueueViewModel

    var body: some View {
        List(selection: $model.selectedJobID) {
            if !model.runningJobs.isEmpty {
                Section("Active") { ForEach(model.runningJobs) { JobRow(model: model, job: $0).tag($0.id) } }
            }
            Section("Queued (\(model.queuedJobs.count))") {
                if model.queuedJobs.isEmpty { Text("Nothing waiting").foregroundStyle(.secondary) }
                ForEach(model.queuedJobs) { JobRow(model: model, job: $0).tag($0.id) }
            }
            Section("Recent") {
                if model.recentJobs.isEmpty { Text("No finished jobs").foregroundStyle(.secondary) }
                ForEach(model.recentJobs) { JobRow(model: model, job: $0).tag($0.id) }
            }
        }
    }
}

struct JobRow: View {
    let model: QueueViewModel
    let job: Job

    var body: some View {
        TimelineView(.periodic(from: .now, by: 1)) { context in
            VStack(alignment: .leading, spacing: 3) {
                HStack {
                    StateBadge(job: job)
                    Text(job.argv.first.map { ($0 as NSString).lastPathComponent } ?? job.id).bold()
                    Spacer()
                    Text(timing(now: context.date)).font(.caption.monospacedDigit()).foregroundStyle(.secondary)
                }
                Text(Display.commandLine(job.argv)).font(.caption).lineLimit(1).foregroundStyle(.secondary)
                HStack(spacing: 6) {
                    Text(job.shortCommit).font(.caption.monospaced())
                    if !job.branch.isEmpty { Text(job.branch).font(.caption) }
                }.foregroundStyle(.secondary)
                if case .stale(let age) = Display.freshness(of: job, now: context.date) {
                    Label("No output for \(Display.duration(age))", systemImage: "clock.badge.exclamationmark")
                        .font(.caption).foregroundStyle(.orange)
                }
            }
        }
        .contextMenu {
            if model.canCancel(job) { Button("Cancel Job…") { Task { await model.cancel(job) } } }
        }
        .padding(.vertical, 2)
    }

    private func timing(now: Date) -> String {
        let fetched = model.snapshot?.fetchedAt ?? now
        if let run = Display.runSeconds(of: job, fetchedAt: fetched, now: now) { return Display.duration(run) }
        return "queued " + Display.duration(Display.queueSeconds(of: job, fetchedAt: fetched, now: now))
    }
}

struct StateBadge: View {
    let job: Job
    var body: some View {
        Text(Display.label(for: job.state)).font(.caption2.weight(.semibold)).textCase(.uppercase)
            .padding(.horizontal, 6).padding(.vertical, 2)
            .background(tint.opacity(0.2), in: RoundedRectangle(cornerRadius: 4))
    }
    private var tint: Color {
        switch job.state {
        case .outcome(.succeeded): .green
        case .outcome(.failed), .outcome(.timedOut): .red
        case .outcome(.cancelled): .gray
        case .outcome: .secondary
        case .phase(.running): .blue
        case .phase(.queued): .secondary
        case .phase: .orange
        }
    }
}

struct JobDetail: View {
    @Bindable var model: QueueViewModel
    let job: Job

    var body: some View {
        TimelineView(.periodic(from: .now, by: 1)) { context in
            let fetched = model.snapshot?.fetchedAt ?? context.date
            VStack(alignment: .leading, spacing: 12) {
                HStack {
                    StateBadge(job: job)
                    Text(job.id).font(.title3.bold())
                    Spacer()
                    if model.canCancel(job) {
                        Button("Cancel Job", role: .destructive) { Task { await model.cancel(job) } }
                            .disabled(model.actionInFlight)
                    }
                }
                Grid(alignment: .leading, horizontalSpacing: 12, verticalSpacing: 4) {
                    row("Command", Display.commandLine(job.argv))
                    row("Commit", job.commit + (job.branch.isEmpty ? " (detached)" : "  \(job.branch)"))
                    row("Source", job.sourcePath)
                    row("Queued for", Display.duration(Display.queueSeconds(of: job, fetchedAt: fetched, now: context.date)))
                    if let run = Display.runSeconds(of: job, fetchedAt: fetched, now: context.date) {
                        row("Run time", Display.duration(run))
                    }
                    if let code = job.exitCode { row("Exit code", String(code)) }
                    row("Last output", outputLine(now: context.date))
                }
                if let d = job.diagnostic {
                    DiagnosticView(title: d.code, message: d.message, hint: d.hint)
                }
                ForEach(job.assetDiagnostics ?? [], id: \.path) {
                    DiagnosticView(title: $0.path, message: $0.message, hint: $0.hint)
                }
                Divider()
                Text("Captured output").font(.headline)
                // Keyed by job so a newly selected job opens at its latest lines.
                LogView(text: model.logText, error: model.logError).id(job.id)
            }
            .padding()
        }
    }

    private func row(_ label: String, _ value: String) -> some View {
        GridRow {
            Text(label).foregroundStyle(.secondary).gridColumnAlignment(.trailing)
            Text(value).textSelection(.enabled).lineLimit(2)
        }
    }

    private func outputLine(now: Date) -> String {
        switch Display.freshness(of: job, now: now) {
        case .waitingForFirstOutput: "Waiting for first output"
        case .fresh(let age): "\(Display.duration(age)) ago"
        case .stale(let age): "Stale: no output for \(Display.duration(age)). The job is not cancelled automatically"
        case .notApplicable:
            job.lastOutputAt.map { $0.formatted(date: .abbreviated, time: .standard) } ?? "None captured"
        }
    }
}

struct DiagnosticView: View {
    let title: String, message: String, hint: String?
    var body: some View {
        VStack(alignment: .leading, spacing: 2) {
            Text(title).font(.caption.monospaced()).foregroundStyle(.secondary)
            Text(message)
            if let hint { Text(hint).foregroundStyle(.secondary) }
        }
        .padding(8).frame(maxWidth: .infinity, alignment: .leading)
        .background(.red.opacity(0.1), in: RoundedRectangle(cornerRadius: 6))
    }
}

struct LogView: View {
    let text: String?
    let error: String?
    var body: some View {
        ScrollView {
            if let error {
                Text(error).foregroundStyle(.red).frame(maxWidth: .infinity, alignment: .leading)
            } else if let text {
                Text(text.isEmpty ? "No output captured yet." : text)
                    .font(.system(.caption, design: .monospaced)).textSelection(.enabled)
                    .frame(maxWidth: .infinity, alignment: .leading)
            } else {
                ProgressView().frame(maxWidth: .infinity)
            }
        }
        // Open at the newest lines and keep following them as output grows.
        // Scrolling up leaves the anchor, so intentional scrollback is kept.
        .defaultScrollAnchor(.bottom)
        .padding(8)
        .background(.quaternary.opacity(0.5), in: RoundedRectangle(cornerRadius: 6))
    }
}
