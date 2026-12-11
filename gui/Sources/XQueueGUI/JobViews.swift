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
                if model.queuedJobs.isEmpty { Text("None").foregroundStyle(.secondary) }
                ForEach(model.queuedJobs) { JobRow(model: model, job: $0).tag($0.id) }
            }
            Section("History") {
                if model.historyJobs.isEmpty { Text("No completed jobs").foregroundStyle(.secondary) }
                ForEach(model.historyJobs) { JobRow(model: model, job: $0).tag($0.id) }
            }
        }
        // Edit > Copy (Command-C) on the selected row copies its job-N reference.
        .copyable(model.selectedJob.map { [$0.reference] } ?? [])
    }
}

struct JobRow: View {
    let model: QueueViewModel
    let job: Job

    var body: some View {
        TimelineView(.periodic(from: .now, by: 1)) { context in
            let timing = timing(now: context.date)
            VStack(alignment: .leading, spacing: 3) {
                HStack(alignment: .firstTextBaseline) {
                    Text(job.title.headline).bold().lineLimit(1).truncationMode(.middle)
                    Spacer(minLength: 8)
                    Text(timing).font(.caption.monospacedDigit()).foregroundStyle(.secondary)
                }
                HStack(spacing: 6) {
                    StateBadge(job: job)
                    Text(job.reference).font(.caption.monospaced()).lineLimit(1).truncationMode(.middle)
                    if job.showsSequence, let number = job.sequenceLabel {
                        Text(number).font(.caption2).foregroundStyle(.tertiary)
                    }
                    if let note = job.completionNote ?? job.title.detail {
                        Text(note).font(.caption).lineLimit(1).truncationMode(.tail)
                    }
                }.foregroundStyle(.secondary)
                BranchCommit(job: job, font: .caption)
                if case .stale(let age) = Display.freshness(of: job, now: context.date) {
                    Label("No output for \(Display.duration(age))", systemImage: "clock.badge.exclamationmark")
                        .font(.caption).foregroundStyle(.orange)
                }
            }
            .accessibilityElement(children: .combine)
            .accessibilityLabel(Display.accessibilityLabel(for: job, timing: timing))
        }
        .accessibilityAction(named: "Copy \(job.reference)") { Pasteboard.copy(job.reference) }
        .contextMenu {
            Button("Copy \(job.reference)") { Pasteboard.copy(job.reference) }
            if model.canCancel(job) {
                Divider()
                Button("Cancel Job…") { Task { await model.cancel(job) } }
            }
        }
        .padding(.vertical, 2)
    }

    private func timing(now: Date) -> String {
        let fetched = model.snapshot?.fetchedAt ?? now
        if let run = Display.runSeconds(of: job, fetchedAt: fetched, now: now) { return Display.duration(run) }
        return "queued " + Display.duration(Display.queueSeconds(of: job, fetchedAt: fetched, now: now))
    }
}

/// Branch and short commit on one line. The branch truncates in the middle;
/// the commit never does, so the pair stays recognizable in a narrow sidebar.
struct BranchCommit: View {
    let job: Job
    var font: Font = .body

    var body: some View {
        HStack(spacing: 6) {
            Image(systemName: "arrow.triangle.branch").accessibilityHidden(true)
            Text(job.branchLabel).lineLimit(1).truncationMode(.middle)
                .foregroundStyle(job.hasBranch ? .primary : .secondary)
            Text(job.shortCommit).font(font.monospaced()).fixedSize().foregroundStyle(.secondary)
        }
        .font(font)
        .foregroundStyle(.secondary)
    }
}

struct CopyReferenceButton: View {
    let reference: String
    @State private var copied = false

    var body: some View {
        Button {
            Pasteboard.copy(reference)
            copied = true
            Task { try? await Task.sleep(for: .seconds(1.5)); copied = false }
        } label: {
            Label(copied ? "Copied \(reference)" : "Copy \(reference)",
                  systemImage: copied ? "checkmark" : "doc.on.doc")
        }
        .labelStyle(.iconOnly)
        .buttonStyle(.borderless)
        .help("Copy \(reference) to give to the agent that submitted it")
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
                VStack(alignment: .leading, spacing: 4) {
                    HStack(alignment: .firstTextBaseline) {
                        Text(job.title.headline).font(.title3.bold()).textSelection(.enabled)
                        Spacer()
                        if model.canCancel(job) {
                            Button("Cancel Job", role: .destructive) { Task { await model.cancel(job) } }
                                .disabled(model.actionInFlight)
                        }
                    }
                    if let detail = job.title.detail { Text(detail).foregroundStyle(.secondary) }
                    HStack(spacing: 8) {
                        StateBadge(job: job)
                        Text(job.reference).font(.body.monospaced()).textSelection(.enabled)
                        CopyReferenceButton(reference: job.reference).id(job.reference)
                        if job.showsSequence, let number = job.sequenceLabel {
                            Text("queue \(number)").font(.caption).foregroundStyle(.secondary)
                                .help("Position in admission order. Use \(job.reference), not \(number), with xq.")
                        }
                        BranchCommit(job: job).padding(.leading, 4)
                    }
                }
                Grid(alignment: .leading, horizontalSpacing: 12, verticalSpacing: 4) {
                    GridRow(alignment: .firstTextBaseline) {
                        Text("Command").foregroundStyle(.secondary).gridColumnAlignment(.trailing)
                        CommandText(command: Display.commandLine(job.argv)).id(job.id)
                    }
                    row("Branch", job.branchLabel)
                    row("Commit", job.commit, monospaced: true)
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
                LogView(text: model.logText, error: model.logError).frame(minHeight: 120).id(job.id)
            }
            .padding()
        }
    }

    private func row(_ label: String, _ value: String, monospaced: Bool = false) -> some View {
        GridRow(alignment: .firstTextBaseline) {
            Text(label).foregroundStyle(.secondary).gridColumnAlignment(.trailing)
            // The full value is kept: argv, commit and paths are never truncated.
            Text(value).font(monospaced ? .body.monospaced() : .body)
                .textSelection(.enabled)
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

/// The full argv, shown in full for ordinary commands. A very long command is
/// folded to three lines so the output below keeps its space. Show more reveals
/// every argument in a bounded, scrollable area so diagnostics and the log stay
/// usable in a small window; the text stays selectable either way.
struct CommandText: View {
    let command: String
    @State private var expanded = false
    private var isLong: Bool { command.count > 180 }

    var body: some View {
        VStack(alignment: .leading, spacing: 2) {
            if expanded && isLong {
                ScrollView {
                    Text(command).font(.body.monospaced()).textSelection(.enabled)
                        .frame(maxWidth: .infinity, alignment: .leading)
                }
                .frame(maxHeight: 140)
            } else {
                Text(command).font(.body.monospaced()).textSelection(.enabled)
                    .lineLimit(isLong ? 3 : nil)
            }
            if isLong {
                Button(expanded ? "Show less" : "Show more") { expanded.toggle() }
                    .buttonStyle(.link).font(.caption)
            }
        }
        .contextMenu { Button("Copy Command") { Pasteboard.copy(command) } }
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
