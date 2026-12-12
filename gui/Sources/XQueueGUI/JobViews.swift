import AppKit
import SwiftUI
import XQCore

struct JobSidebar: View {
    let model: QueueViewModel
    @State private var search = JobSearch()
    @State private var index = JobSearch.Index()
    @FocusState private var hasFocus: Bool

    var body: some View {
        let results = search.results(active: model.runningJobs, queued: model.queuedJobs,
                                     history: model.historyJobs, index: index)
        ScrollViewReader { reader in
            VStack(spacing: 0) {
                searchBar {
                    guard let id = results.firstMatchID else { return }
                    model.selectedJobID = id
                    hasFocus = true
                    reader.scrollTo(id)
                }
                jobList(results)
            }
            .onChange(of: search) { _, _ in
                if results.isFiltering {
                    // Centering the first row keeps its section heading in view.
                    if let top = results.active.first?.id ?? results.firstMatchID {
                        reader.scrollTo(top, anchor: .center)
                    }
                } else if let id = model.selectedJobID {
                    // Clearing the search reveals the open job, even deep in history.
                    reader.scrollTo(id)
                }
            }
        }
        // The sidebar can arrive after the initial window focus pass.
        .task { hasFocus = true }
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
        .task(id: model.status?.jobs.map(\.id)) {
            let updated = await index.updating(with: model.status?.jobs ?? [])
            if !Task.isCancelled { index = updated }
        }
    }

    private func searchBar(submit: @escaping () -> Void) -> some View {
        HStack(spacing: 8) {
            SearchField(label: "Search jobs", identifier: "job-search", text: $search.text) { _ in
                submit()
            } cancel: {
                search.text = ""
                hasFocus = true
            }
            .help("Search by job ID, title, command, branch or commit. Active jobs stay visible.")
            Toggle(isOn: $search.unsuccessfulOnly) {
                Label("Unsuccessful jobs only", systemImage: search.unsuccessfulOnly
                      ? "line.3.horizontal.decrease.circle.fill" : "line.3.horizontal.decrease.circle")
            }
            .labelStyle(.iconOnly)
            .toggleStyle(.button)
            .buttonStyle(.borderless)
            .font(.title3)
            .foregroundStyle(search.unsuccessfulOnly ? Color.accentColor : .secondary)
            .help("Show failed, cancelled and timed-out jobs. Active jobs stay visible.")
            .accessibilityIdentifier("job-filter-unsuccessful")
        }
        .padding(.horizontal, 12)
        .padding(.top, 8)
        .padding(.bottom, 5)
    }

    private func jobList(_ results: JobSearch.Results) -> some View {
        List(selection: Binding(get: { results.visibleSelection(model.selectedJobID) }, set: { id in
            // Removing a filtered row can send a transient deselection.
            // Only an explicit row choice should switch the open detail.
            if let id { model.selectedJobID = id }
        })) {
            section("Active", jobs: results.active)
            section("Queued (\(results.queued.count))", jobs: results.queued)
            section(search.unsuccessfulOnly ? "Unsuccessful" : "History", jobs: results.history)
            if results.isFiltering && results.firstMatchID == nil {
                VStack(spacing: 6) {
                    Text(search.unsuccessfulOnly && search.text.isEmpty ? "No unsuccessful jobs" : "No matching jobs")
                        .font(.callout.weight(.medium))
                        .accessibilityIdentifier("job-search-empty")
                    Button("Clear Filters") { search = JobSearch() }
                        .buttonStyle(.link)
                        .accessibilityIdentifier("job-search-clear")
                }
                .frame(maxWidth: .infinity)
                .padding(.vertical, 16)
                .selectionDisabled()
            }
        }
        .focused($hasFocus)
        // Edit > Copy belongs to the focused list, never to either search field.
        .copyable(results.visibleSelection(model.selectedJobID).map { [$0] } ?? [])
    }

    @ViewBuilder
    private func section(_ title: String, jobs: [Job]) -> some View {
        if !jobs.isEmpty {
            Section {
                ForEach(jobs) { job in
                    JobRow(model: model, job: job, sidebarHasFocus: hasFocus)
                        .tag(job.id)
                        .accessibilityIdentifier("job-row-\(job.id)")
                }
            } header: {
                Text(title).font(.callout.weight(.semibold))
                    .foregroundStyle(Color(nsColor: .labelColor))
            }
        }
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
                LogView(model: model, jobID: job.id, output: output, freshness: Display.freshness(of: job, now: now))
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
    let model: QueueViewModel
    let jobID: String
    let output: JobOutput
    let freshness: OutputFreshness
    @State private var atLatest = true
    @State private var navigation: LogNavigation?
    @State private var displayed = ""
    @State private var displayedTail = LogDepth.standard.rawValue
    @State private var finding = false
    @State private var focusRequest = 0
    @State private var query = ""
    @State private var matches = LogSearch()
    @Environment(\.colorScheme) private var colorScheme

    var body: some View {
        VStack(alignment: .leading, spacing: 7) {
            header
            if finding { findBar }
            switch output {
            case .captured(let text, _):
                LogTextView(text: displayed, match: matches.current, navigation: navigation, atLatest: $atLatest)
                    .background(.quaternary.opacity(0.5), in: RoundedRectangle(cornerRadius: 6))
                    .onChange(of: text, initial: true) { _, raw in
                        let updated = LogText.displayed(raw)
                        let depthChanged = displayedTail != model.logTail
                        let retained = matches.current.flatMap {
                            LogText.retained($0, from: displayed, in: updated, depthChanged: depthChanged)
                        }
                        displayed = updated
                        matches = LogSearch(query, in: updated, retaining: retained)
                        if depthChanged {
                            displayedTail = model.logTail
                            // A new document starts at the end. Reveal the result
                            // once for a deliberate change, never on a routine poll.
                            atLatest = true
                            navigation = finding && matches.current != nil ? LogNavigation(target: .match) : nil
                        }
                    }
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

    private var header: some View {
        HStack(spacing: 6) {
            if case .captured(_, let issue?) = output {
                Text("Last captured output").font(.headline).help(issue)
            } else {
                Text("Captured output").font(.headline)
            }
            if finding || model.logTail != LogDepth.standard.rawValue { depthPicker }
            Spacer(minLength: 0)
            if case .captured(_, let issue) = output {
                if issue == nil, case .stale(let age) = freshness {
                    Label("No new output for \(Display.duration(age))", systemImage: "clock")
                        .font(.caption).foregroundStyle(NoticeLevel.warning.tint(in: colorScheme))
                }
                if !atLatest {
                    Button("Jump to Latest") { navigation = LogNavigation(target: .latest) }
                        .controlSize(.small)
                        .accessibilityIdentifier("jump-to-latest")
                }
                Button {
                    finding = true
                    focusRequest += 1
                } label: {
                    Label("Find in Output", systemImage: "magnifyingglass").labelStyle(.iconOnly)
                }
                .buttonStyle(.borderless)
                .keyboardShortcut("f")
                .help("Find in the loaded output, up to the latest \(model.logTail) lines (⌘F)")
                .accessibilityIdentifier("log-find")
            }
        }
        .padding(.leading, 12)
    }

    private var depthPicker: some View {
        Picker("Output line limit", selection: Binding(
            get: { LogDepth(rawValue: model.logTail) ?? .standard },
            set: { depth in
                Task { await model.requestLogDepth(depth, for: jobID) }
            }
        )) {
            ForEach(LogDepth.allCases, id: \.self) { depth in
                Text("Up to \(depth.rawValue) lines").tag(depth)
            }
        }
        .labelsHidden()
        .pickerStyle(.menu)
        .buttonStyle(.borderless)
        .font(.caption)
        .controlSize(.small)
        .fixedSize()
        .disabled(model.connectionError != nil || model.isRefreshing)
        .help("Load the latest lines for this job. Each read is limited to 1 MiB.")
        .accessibilityLabel("Output line limit")
        .accessibilityValue("Up to \(model.logTail) lines")
        .accessibilityHint("Loads the latest lines for this job, up to 1 MiB.")
        .accessibilityIdentifier("log-find-scope")
    }

    private var hasOutput: Bool {
        if case .captured = output { return true }
        return false
    }

    private var findBar: some View {
        HStack(spacing: 8) {
            SearchField(label: "Find in output", identifier: "log-find-field", text: $query,
                        focusRequest: focusRequest, offersDiagnostics: true, submit: move, cancel: closeFind)
                .help("Find text, or use the magnifying glass to find errors or warnings")
                .onChange(of: query) { _, term in
                    matches = LogSearch(term, in: hasOutput ? displayed : "")
                    navigation = LogNavigation(target: .match)
                }
            if hasOutput, !query.isEmpty {
                Text(resultLabel).font(.caption.monospacedDigit()).foregroundStyle(.secondary)
                    .fixedSize()
                    .accessibilityIdentifier("log-find-result")
            }
            ControlGroup {
                Button { move(backwards: true) } label: {
                    Label("Previous Match", systemImage: "chevron.left")
                }
                .help("Previous match (⇧⌘G)")
                .keyboardShortcut("g", modifiers: [.shift, .command])
                .accessibilityIdentifier("log-find-previous")
                Button { move(backwards: false) } label: {
                    Label("Next Match", systemImage: "chevron.right")
                }
                .help("Next match (⌘G)")
                .keyboardShortcut("g")
                .accessibilityIdentifier("log-find-next")
            }
            .labelStyle(.iconOnly)
            .frame(width: 56)
            .disabled(!hasOutput || matches.current == nil)
            Button("Done", action: closeFind)
                .accessibilityIdentifier("log-find-done")
        }
        .controlSize(.small)
    }

    private var resultLabel: String {
        if matches.hasMore { return "\(matches.count)+ matches" }
        guard let position = matches.position else { return "No matches" }
        return "\(position) of \(matches.count)"
    }

    private func move(backwards: Bool) {
        guard hasOutput, matches.current != nil else { return }
        matches.move(backwards: backwards)
        navigation = LogNavigation(target: .match)
    }

    private func closeFind() {
        finding = false
        query = ""
        matches = LogSearch()
        navigation = LogNavigation(target: .focus)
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
