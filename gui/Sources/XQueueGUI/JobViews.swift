import AppKit
import SwiftUI
import XQCore

struct JobSidebar: View {
    @Bindable var model: QueueViewModel
    @FocusState private var hasFocus: Bool

    var body: some View {
        List(selection: $model.selectedJobID) {
            if !model.runningJobs.isEmpty {
                Section {
                    ForEach(model.runningJobs, content: row)
                } header: {
                    sectionHeader("Active")
                }
            }
            if !model.queuedJobs.isEmpty {
                Section {
                    ForEach(model.queuedJobs, content: row)
                } header: {
                    sectionHeader("Queued (\(model.queuedJobs.count))")
                }
            }
            if !model.historyJobs.isEmpty {
                Section {
                    ForEach(model.historyJobs, content: row)
                } header: {
                    sectionHeader("History")
                }
            }
        }
        .focused($hasFocus)
        // The sidebar can arrive after the initial window focus pass.
        .task { hasFocus = true }
        // Edit > Copy (Command-C) on the selected row copies the exact CLI reference.
        .copyable(model.selectedJob.map { [$0.reference] } ?? [])
        .safeAreaInset(edge: .bottom, spacing: 0) {
            if let notice = model.status?.historyNotice {
                Text(notice)
                    .font(.caption).foregroundStyle(.secondary)
                    .fixedSize(horizontal: false, vertical: true)
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .padding(12)
                    .background(.bar)
                    .accessibilityIdentifier("omitted-history")
            }
        }
    }

    private func sectionHeader(_ title: String) -> some View {
        Text(title).font(.callout.weight(.semibold))
            .foregroundStyle(Color(nsColor: .labelColor))
    }

    private func row(_ job: Job) -> some View {
        JobRow(model: model, job: job, sidebarHasFocus: hasFocus).tag(job.id)
    }
}

struct JobRow: View {
    let model: QueueViewModel
    let job: Job
    let sidebarHasFocus: Bool
    @Environment(\.appearsActive) private var appearsActive

    var body: some View {
        let cancel = model.cancelAction(for: job)
        TimelineView(.periodic(from: .now, by: 1)) { context in
            let fetchedAt = model.snapshot?.fetchedAt ?? context.date
            let now = model.connectionError == nil ? context.date : fetchedAt
            let timing = Display.sidebarTiming(for: job, fetchedAt: fetchedAt, now: now)
            let selected = model.selectedJobID == job.id
            let emphasized = selected && sidebarHasFocus && appearsActive
            let foreground = emphasized ? selectedForeground : .primary
            let metadata = selected ? foreground : .secondary
            VStack(alignment: .leading, spacing: 3) {
                HStack(alignment: .firstTextBaseline) {
                    Text(job.title.headline).bold().lineLimit(1).truncationMode(.middle)
                        .foregroundStyle(foreground)
                    Spacer(minLength: 8)
                    Text(timing).font(.caption.monospacedDigit()).foregroundStyle(metadata)
                }
                HStack(spacing: 6) {
                    if job.phase != .queued && job.phase != .running {
                        StateBadge(job: job, foreground: foreground, plain: emphasized)
                    }
                    Text(job.reference).font(.caption.monospaced()).lineLimit(1).truncationMode(.middle)
                    if job.showsSequence, let number = job.sequenceLabel {
                        Text(number).font(.caption2)
                    }
                    if let note = rowNote {
                        Text(note).font(.caption).lineLimit(1).truncationMode(.tail)
                    }
                }.foregroundStyle(metadata)
                BranchCommit(job: job, foreground: foreground, metadata: metadata)
            }
            .accessibilityElement(children: .combine)
            .accessibilityLabel(Display.accessibilityLabel(for: job, timing: timing))
        }
        .accessibilityAction(named: "Copy \(job.reference)") { Pasteboard.copy(job.reference) }
        .contextMenu {
            Button("Copy \(job.reference)") { Pasteboard.copy(job.reference) }
            Button("Copy for Agent") { [repositoryPath = model.snapshot?.worktreePath] in
                Pasteboard.copy(job.agentSummary(repositoryPath: repositoryPath))
            }
            if model.canCancel(job) {
                Divider()
                Button("Cancel Job…") { Task { await cancel() } }
            }
        }
        .padding(.vertical, 2)
    }

    private var selectedForeground: Color {
        Color(nsColor: NSColor(name: nil) { appearance in
            var foreground = NSColor.alternateSelectedControlTextColor
            appearance.performAsCurrentDrawingAppearance {
                guard let accent = NSColor.controlAccentColor.usingColorSpace(.sRGB) else { return }
                // The native sidebar highlights with the accent, rather than the text selection color.
                func linear(_ component: CGFloat) -> CGFloat {
                    component <= 0.04045 ? component / 12.92 : pow((component + 0.055) / 1.055, 2.4)
                }
                let luminance = 0.2126 * linear(accent.redComponent)
                    + 0.7152 * linear(accent.greenComponent)
                    + 0.0722 * linear(accent.blueComponent)
                foreground = luminance > 0.179 ? .black : .white
            }
            return foreground
        })
    }

    private var rowNote: String? {
        if model.selectedJobID != job.id, let completion = job.completionNote { return completion }
        return job.title.detail
    }
}

/// Branch and short commit on one line. The branch truncates in the middle;
/// the commit never does, so the pair stays recognizable in a narrow sidebar.
struct BranchCommit: View {
    let job: Job
    let foreground: Color
    let metadata: Color

    var body: some View {
        HStack(spacing: 6) {
            Image(systemName: "arrow.triangle.branch").accessibilityHidden(true)
            Text(job.branchLabel).lineLimit(1).truncationMode(.middle)
                .foregroundStyle(job.hasBranch ? foreground : metadata)
            if let input = job.inputLabel { Text(input).fontWeight(.medium).fixedSize() }
            Text(job.shortCommit).font(.caption.monospaced()).fixedSize()
        }
        .font(.caption)
        .foregroundStyle(metadata)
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
    var foreground: Color = .primary
    var plain = false
    var body: some View {
        let label = Display.label(for: job.state)
        Text(label.prefix(1).uppercased() + label.dropFirst())
            .font(.caption.weight(.medium)).foregroundStyle(foreground)
            .padding(.horizontal, 6).padding(.vertical, 2)
            .background(tint.opacity(plain ? 0 : 0.2), in: RoundedRectangle(cornerRadius: 4))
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
                diagnostics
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
                    let cancel = model.cancelAction(for: job)
                    Button("Cancel Job", role: .destructive) { Task { await cancel() } }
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

    @ViewBuilder
    private var diagnostics: some View {
        let assets = job.assetDiagnostics ?? []
        if let message = job.diagnostic?.message ?? assets.first?.message {
            let primary = job.diagnostic?.detailText
            let assetDetails = assets.map { asset in
                [asset.path, asset.objectId, asset.code, asset.message, asset.hint].compactMap { $0 }.joined(separator: "\n")
            }
            let details = ([primary].compactMap { $0 } + assetDetails).joined(separator: "\n\n")
            Notice(diagnosticLevel, title: message, details: details, detailsID: "job-diagnostic-details",
                   detailsContext: "\(job.reference) diagnostic")
                .accessibilityIdentifier("job-diagnostics")
        }
    }

    private var diagnosticLevel: NoticeLevel {
        switch job.state {
        case .outcome(.failed): .failure
        case .outcome(.timedOut), .phase(.queued), .phase(.stopping), .phase(.restoring): .warning
        default: .information
        }
    }
}

private struct JobDetails: View {
    let job: Job

    var body: some View {
        DisclosureGroup {
            ScrollView {
                Grid(alignment: .leading, horizontalSpacing: 12, verticalSpacing: 6) {
                    if let input = job.inputLabel { field("Input", input) }
                    if let directory = job.workingDir {
                        field("Working directory", directory).help("Relative to the submitting worktree.")
                    }
                    if let isolation = job.isolationLabel {
                        field("Isolated", isolation).help("Whether the submitter marked the job as safe to run in parallel.")
                    }
                    field("Command", Display.commandLine(job.argv), monospaced: true)
                    field("Branch", job.branchLabel)
                    field("Commit", job.commit, monospaced: true)
                    field("Worktree", job.sourcePath)
                }
                .frame(maxWidth: .infinity, alignment: .leading)
                .padding(.vertical, 6)
            }
            .frame(maxHeight: 112)
            .accessibilityIdentifier("job-details-fields")
        } label: {
            Text("Job Details").font(.headline).accessibilityIdentifier("job-details")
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

private struct LogView: View {
    let output: JobOutput
    let freshness: OutputFreshness
    @State private var viewport: Viewport?
    @Environment(\.colorScheme) private var colorScheme

    private struct Viewport: Equatable, Sendable {
        var size: CGSize
        var atLatest: Bool
    }

    var body: some View {
        ScrollViewReader { reader in
            VStack(alignment: .leading, spacing: 7) {
                HStack {
                    Text(outputTitle).font(.headline)
                        .padding(.leading, 12)
                        .help(refreshIssue ?? "")
                    Spacer(minLength: 0)
                    if case .captured(_, let issue) = output {
                        if issue == nil, case .stale(let age) = freshness {
                            Label("No new output for \(Display.duration(age))", systemImage: "clock")
                                .font(.caption).foregroundStyle(NoticeLevel.warning.tint(in: colorScheme))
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

    private var refreshIssue: String? {
        if case .captured(_, let issue) = output { return issue }
        return nil
    }

    private var outputTitle: String {
        refreshIssue == nil ? "Captured output" : "Last captured output"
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
