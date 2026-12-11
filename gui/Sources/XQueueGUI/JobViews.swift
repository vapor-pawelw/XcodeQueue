import SwiftUI
import XQCore

struct JobSidebar: View {
    @Bindable var model: QueueViewModel
    @FocusState private var hasFocus: Bool

    var body: some View {
        List(selection: $model.selectedJobID) {
            if !model.runningJobs.isEmpty {
                Section("Active") { ForEach(model.runningJobs) { JobRow(model: model, job: $0).tag($0.id) } }
            }
            if !model.queuedJobs.isEmpty {
                Section("Queued (\(model.queuedJobs.count))") {
                    ForEach(model.queuedJobs) { JobRow(model: model, job: $0).tag($0.id) }
                }
            }
            if !model.historyJobs.isEmpty {
                Section("History") {
                    ForEach(model.historyJobs) { JobRow(model: model, job: $0).tag($0.id) }
                }
            }
        }
        .focused($hasFocus)
        // The sidebar can arrive after the initial window focus pass.
        .task { hasFocus = true }
        // Edit > Copy (Command-C) on the selected row copies the exact CLI reference.
        .copyable(model.selectedJob.map { [$0.reference] } ?? [])
    }
}

struct JobRow: View {
    let model: QueueViewModel
    let job: Job

    var body: some View {
        TimelineView(.periodic(from: .now, by: 1)) { context in
            let fetchedAt = model.snapshot?.fetchedAt ?? context.date
            let now = model.connectionError == nil ? context.date : fetchedAt
            let timing = Display.sidebarTiming(for: job, fetchedAt: fetchedAt, now: now)
            VStack(alignment: .leading, spacing: 3) {
                HStack(alignment: .firstTextBaseline) {
                    Text(job.title.headline).bold().lineLimit(1).truncationMode(.middle)
                    Spacer(minLength: 8)
                    Text(timing).font(.caption.monospacedDigit()).foregroundStyle(.secondary)
                }
                HStack(spacing: 6) {
                    if job.phase != .queued { StateBadge(job: job) }
                    Text(job.reference).font(.caption.monospaced()).lineLimit(1).truncationMode(.middle)
                    if job.showsSequence, let number = job.sequenceLabel {
                        Text(number).font(.caption2).foregroundStyle(.tertiary)
                    }
                    if let note = job.completionNote ?? job.title.detail {
                        Text(note).font(.caption).lineLimit(1).truncationMode(.tail)
                    }
                }.foregroundStyle(.secondary)
                BranchCommit(job: job)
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
}

/// Branch and short commit on one line. The branch truncates in the middle;
/// the commit never does, so the pair stays recognizable in a narrow sidebar.
struct BranchCommit: View {
    let job: Job

    var body: some View {
        HStack(spacing: 6) {
            Image(systemName: "arrow.triangle.branch").accessibilityHidden(true)
            Text(job.branchLabel).lineLimit(1).truncationMode(.middle)
                .foregroundStyle(job.hasBranch ? .primary : .secondary)
            Text(job.shortCommit).font(.caption.monospaced()).fixedSize().foregroundStyle(.secondary)
        }
        .font(.caption)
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
        .accessibilityIdentifier("copy-job-reference")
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
        case .outcome(.failed): .red
        case .outcome(.timedOut): .orange
        case .outcome(.cancelled): .gray
        case .outcome: .secondary
        case .phase(.running): .blue
        case .phase(.queued): .secondary
        case .phase: .orange
        }
    }
}

struct JobDetail: View {
    let model: QueueViewModel
    let job: Job
    let output: JobOutput

    var body: some View {
        TimelineView(.periodic(from: .now, by: 1)) { context in
            let now = model.connectionError == nil ? context.date : model.snapshot?.fetchedAt ?? context.date
            VStack(alignment: .leading, spacing: 10) {
                summary(now: now)
                if job.diagnostic != nil || !(job.assetDiagnostics ?? []).isEmpty {
                    diagnostics
                }
                JobDetails(job: job)
                Divider()
                LogView(output: output, freshness: Display.freshness(of: job, now: now))
                    .frame(minHeight: 120)
            }
            .padding(14)
        }
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("job-detail")
    }

    private func summary(now: Date) -> some View {
        let title = job.title
        return VStack(alignment: .leading, spacing: 5) {
            HStack(alignment: .firstTextBaseline, spacing: 8) {
                Text(title.headline).font(.title3.bold())
                    .lineLimit(2).truncationMode(.middle).help(title.headline)
                    .textSelection(.enabled)
                Spacer(minLength: 0)
                if model.canCancel(job) {
                    Button("Cancel Job", role: .destructive) { Task { await model.cancel(job) } }
                        .disabled(model.actionInFlight)
                        .accessibilityIdentifier("cancel-job")
                }
            }
            if let detail = title.detail {
                Text(detail).font(.callout).foregroundStyle(.secondary)
                    .lineLimit(1).help(detail)
            }
            HStack(spacing: 7) {
                StateBadge(job: job)
                Text(verbatim: job.reference).font(.callout.monospaced())
                    .lineLimit(1).truncationMode(.middle).textSelection(.enabled)
                    .help(job.reference)
                    .accessibilityIdentifier("selected-job-reference")
                CopyReferenceButton(reference: job.reference)
                if job.showsSequence, let number = job.sequenceLabel {
                    Text("Queue \(number)").font(.caption).foregroundStyle(.secondary)
                        .help("Admission order. Use \(job.reference) with xq.")
                }
                Spacer(minLength: 0)
                Text(timing(now: now)).font(.caption.monospacedDigit()).foregroundStyle(.secondary)
            }
        }
    }

    private func timing(now: Date) -> String {
        let fetched = model.snapshot?.fetchedAt ?? now
        let wait = Display.queueTiming(for: job, fetchedAt: fetched, now: now)
        let run = Display.runSeconds(of: job, fetchedAt: fetched, now: now).map { "Ran \(Display.duration($0))" }
        let exit = job.exitCode.flatMap { $0 == 0 ? nil : "Exit \($0)" }
        return [wait, run, exit]
            .compactMap { $0 }.joined(separator: " · ")
    }

    private var diagnostics: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 8) {
                if let diagnostic = job.diagnostic {
                    DiagnosticView(title: diagnostic.code, message: diagnostic.message, hint: diagnostic.hint)
                }
                ForEach(job.assetDiagnostics ?? [], id: \.path) {
                    DiagnosticView(title: $0.path, message: $0.message, hint: $0.hint)
                }
            }
            .padding(8)
            .frame(maxWidth: .infinity, alignment: .leading)
        }
        .frame(maxHeight: 76)
        .background(.red.opacity(0.10), in: RoundedRectangle(cornerRadius: 6))
        .accessibilityIdentifier("job-diagnostics")
    }
}

private struct JobDetails: View {
    let job: Job

    var body: some View {
        DisclosureGroup {
            ScrollView {
                Grid(alignment: .leading, horizontalSpacing: 12, verticalSpacing: 6) {
                    field("Command", Display.commandLine(job.argv), monospaced: true)
                    field("Branch", job.branchLabel)
                    field("Commit", job.commit, monospaced: true)
                    field("Source", job.sourcePath)
                }
                .frame(maxWidth: .infinity, alignment: .leading)
                .padding(.vertical, 6)
            }
            .frame(maxHeight: 112)
            .accessibilityIdentifier("job-details-fields")
        } label: {
            Text("Job Details").accessibilityIdentifier("job-details")
        }
    }

    private func field(_ name: String, _ value: String, monospaced: Bool = false) -> some View {
        GridRow(alignment: .firstTextBaseline) {
            Text(name).foregroundStyle(.secondary).gridColumnAlignment(.trailing)
            Text(verbatim: value).font(monospaced ? .callout.monospaced() : .callout)
                .textSelection(.enabled)
        }
    }
}

private struct DiagnosticView: View {
    let title: String, message: String, hint: String?

    var body: some View {
        VStack(alignment: .leading, spacing: 2) {
            Text(message).font(.callout.weight(.medium))
            if let hint { Text(hint).font(.caption).foregroundStyle(.secondary) }
            Text(title).font(.caption.monospaced()).foregroundStyle(.secondary)
        }
        .textSelection(.enabled)
    }
}

private struct LogView: View {
    let output: JobOutput
    let freshness: OutputFreshness
    @State private var viewport: Viewport?

    private struct Viewport: Equatable, Sendable {
        var size: CGSize
        var atLatest: Bool
    }

    var body: some View {
        ScrollViewReader { reader in
            VStack(alignment: .leading, spacing: 7) {
                HStack {
                    if case .captured(_, let issue?) = output {
                        Label("Last captured output", systemImage: "exclamationmark.circle")
                            .font(.headline).help(issue)
                    } else {
                        Text("Captured output").font(.headline)
                    }
                    Spacer(minLength: 0)
                    if case .captured(_, let issue) = output {
                        if issue == nil, case .stale(let age) = freshness {
                            Label("No new output for \(Display.duration(age))", systemImage: "clock")
                                .font(.caption).foregroundStyle(.orange)
                        }
                        if viewport?.atLatest == false {
                            Button("Jump to Latest") { reader.scrollTo("latest", anchor: .bottom) }
                                .controlSize(.small)
                                .accessibilityIdentifier("jump-to-latest")
                        }
                    }
                }
                switch output {
                case .captured(let text, _):
                    captured(text, reader: reader)
                case .loading:
                    ProgressView("Loading output…").controlSize(.small)
                        .frame(maxWidth: .infinity, maxHeight: .infinity)
                        .accessibilityIdentifier("job-output-loading")
                case .waitingToStart: message("Output appears after the job starts.")
                case .waitingForOutput: message("Waiting for first output…")
                case .empty: message("No captured output to show.")
                case .unavailable(let issue): message(issue, unavailable: true)
                }
            }
        }
    }

    private func captured(_ text: String, reader: ScrollViewProxy) -> some View {
        GeometryReader { available in
            let size = available.size
            ScrollView {
                VStack(spacing: 0) {
                    Text(verbatim: text).font(.system(.caption, design: .monospaced))
                        .textSelection(.enabled)
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .padding(8)
                    Color.clear.frame(height: 1)
                        .id("latest")
                        .onGeometryChange(for: Viewport.self) { geometry in
                            Viewport(size: size, atLatest: geometry.frame(in: .named("job-output")).maxY <= size.height + 2)
                        } action: { current in
                            let wasFollowing = viewport?.atLatest ?? true
                            let resized = viewport?.size != current.size
                            viewport = current
                            // Keep following across a resize or disclosure change.
                            // Measurements at the same size leave scrollback alone.
                            if resized, wasFollowing {
                                Task { reader.scrollTo("latest", anchor: .bottom) }
                            }
                        }
                        .accessibilityHidden(true)
                }
            }
            .coordinateSpace(name: "job-output")
            .defaultScrollAnchor(.bottom)
            .accessibilityIdentifier("job-output")
        }
        .background(.quaternary.opacity(0.5), in: RoundedRectangle(cornerRadius: 6))
    }

    private func message(_ text: String, unavailable: Bool = false) -> some View {
        ScrollView {
            Text(text).font(.callout).foregroundStyle(.secondary).textSelection(.enabled)
                .frame(maxWidth: .infinity, alignment: .leading)
                .padding(12)
        }
        .background(.quaternary.opacity(0.5), in: RoundedRectangle(cornerRadius: 6))
        .accessibilityIdentifier(unavailable ? "job-output-unavailable" : "job-output-placeholder")
    }
}
