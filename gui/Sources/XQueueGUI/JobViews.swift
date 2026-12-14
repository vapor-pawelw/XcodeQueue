import AppKit
import SwiftUI
import XQCore

struct JobSidebar: View {
    let model: QueueViewModel
    @State private var search = JobSearch()
    @State private var index = JobSearch.Index()
    @AppStorage("XQGroupHistoryByBranch") private var groupHistory = false
    @FocusState private var hasFocus: Bool

    var body: some View {
        let results = search.results(active: model.runningJobs, queued: model.queuedJobs,
                                     history: model.historyJobs, index: index)
        let branches = JobSearch.recentBranches(in: model.status?.jobs ?? [])
        ScrollViewReader { reader in
            VStack(spacing: 0) {
                searchBar(branches) {
                    guard let id = results.firstMatchID else { return }
                    model.selectedJobID = id
                    hasFocus = true
                    reader.scrollTo(id)
                }
                if let ref = search.branch {
                    branchFilter(ref, label: branches.first { $0.id == ref }?.label)
                }
                jobList(results)
            }
            .onChange(of: groupHistory) { _, _ in
                if let id = results.visibleSelection(model.selectedJobID) { reader.scrollTo(id) }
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

    private func searchBar(_ branches: [JobSearch.Branch], submit: @escaping () -> Void) -> some View {
        HStack(spacing: 8) {
            SearchField(label: "Search jobs", identifier: "job-search", text: $search.text) { _ in
                submit()
            } cancel: {
                search.text = ""
                hasFocus = true
            }
            .help("Search by title, description, branch name or label, command, commit or job ID. Active jobs stay visible.")
            Menu {
                Toggle("Group History by Branch", isOn: $groupHistory)
                    .accessibilityIdentifier("job-group-history")
                if !branches.isEmpty {
                    Divider()
                    Button("All Branches") { search.branch = nil }
                        .disabled(search.branch == nil)
                    Section("Recent Branches") {
                        ForEach(branches) { item in
                            Button {
                                search.branch = item.id
                            } label: {
                                if search.branch == item.id {
                                    Label(item.label, systemImage: "checkmark")
                                } else {
                                    Text(verbatim: item.label)
                                }
                            }
                            .help(item.id)
                        }
                    }
                }
            } label: {
                Label("Branches", systemImage: "arrow.triangle.branch")
            }
            .labelStyle(.iconOnly)
            .menuStyle(.borderlessButton)
            .menuIndicator(.hidden)
            .fixedSize()
            .foregroundStyle(groupHistory || search.branch != nil ? Color.accentColor : .secondary)
            .help("Filter by branch or group history. Active jobs stay visible.")
            .accessibilityIdentifier("job-branches")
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

    private func branchFilter(_ ref: String, label: String?) -> some View {
        let branch = ref.isEmpty ? "Detached HEAD" : ref
        return HStack(spacing: 5) {
            Image(systemName: "arrow.triangle.branch").accessibilityHidden(true)
            Text(verbatim: label ?? branch).lineLimit(1).truncationMode(.middle).help(branch)
            Spacer(minLength: 0)
            Button { search.branch = nil } label: {
                Label("Clear branch filter", systemImage: "xmark.circle.fill")
            }
            .labelStyle(.iconOnly).buttonStyle(.borderless)
            .accessibilityIdentifier("job-clear-branch")
        }
        .font(.callout)
        .padding(.horizontal, 8).padding(.vertical, 4)
        .background(.quaternary, in: RoundedRectangle(cornerRadius: 6))
        .padding(.horizontal, 12).padding(.bottom, 4)
    }

    private func jobList(_ results: JobSearch.Results) -> some View {
        List(selection: Binding(get: { results.visibleSelection(model.selectedJobID) }, set: { id in
            // Removing a filtered row can send a transient deselection.
            // Only an explicit row choice should switch the open detail.
            if let id { model.selectedJobID = id }
        })) {
            section("Active", jobs: results.active)
            section("Queued (\(results.queued.count))", jobs: results.queued)
            if groupHistory && search.branch == nil {
                ForEach(results.historyByBranch) { group in
                    section(group.label, jobs: group.jobs, groupedBranch: group.id)
                }
            } else {
                section(search.unsuccessfulOnly ? "Unsuccessful" : "History", jobs: results.history)
            }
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
        // The inset list uses macOS's solid selection behind the small captions.
        .listStyle(.inset)
        .accessibilityLabel("Jobs")
        .focused($hasFocus)
        // Edit > Copy belongs to the focused list, never to either search field.
        .copyable(results.visibleSelection(model.selectedJobID).map { [$0] } ?? [])
    }

    @ViewBuilder
    private func section(_ title: String, jobs: [Job], groupedBranch: String? = nil) -> some View {
        if !jobs.isEmpty {
            Section {
                ForEach(jobs) { job in
                    JobRow(model: model, job: job, grouped: groupedBranch != nil, branch: $search.branch)
                        .tag(job.id)
                        .listRowSeparator(.hidden)
                        .accessibilityIdentifier("job-row-\(job.id)")
                }
            } header: {
                HStack(spacing: 5) {
                    if groupedBranch != nil {
                        Image(systemName: "arrow.triangle.branch").accessibilityHidden(true)
                    }
                    Text(verbatim: title).lineLimit(1).truncationMode(.middle)
                    if groupedBranch != nil {
                        Text("(\(jobs.count))").monospacedDigit().fixedSize()
                    }
                }
                .font(.callout.weight(.semibold))
                .foregroundStyle(Color(nsColor: .labelColor))
                .help(groupedBranch.flatMap { $0.isEmpty ? nil : $0 } ?? title)
            }
            .listSectionSeparator(.hidden)
        }
    }
}

private struct JobRow: View {
    let model: QueueViewModel
    let job: Job
    let grouped: Bool
    @Binding var branch: String?

    var body: some View {
        let cancel = model.cancelAction(for: job)
        Group {
            if job.isTerminal {
                row(now: model.snapshot?.fetchedAt ?? .now)
            } else {
                TimelineView(.periodic(from: .now, by: 1)) { context in
                    row(now: context.date)
                }
            }
        }
        .accessibilityAction(named: "Copy \(job.reference)") { Pasteboard.copy(job.reference) }
        .contextMenu {
            Button("Copy \(job.reference)") { Pasteboard.copy(job.reference) }
            Button("Copy for Agent") { [repositoryPath = model.snapshot?.worktreePath] in
                Pasteboard.copy(job.agentSummary(repositoryPath: repositoryPath))
            }
            Divider()
            if branch == job.branch {
                Button("Show All Branches") { branch = nil }
            } else {
                Button(job.hasBranch ? "Filter by This Branch" : "Filter by Detached HEAD") {
                    branch = job.branch
                }
            }
            if model.canCancel(job) {
                Divider()
                Button("Cancel Job…") { Task { await cancel() } }
                    .disabled(model.actionInFlight)
            }
        }
        .padding(.vertical, 3)
    }

    private func row(now: Date) -> some View {
        let fetched = model.snapshot?.fetchedAt ?? now
        let timing = Display.sidebarTiming(for: job, fetchedAt: fetched, now: model.connectionError == nil ? now : fetched)
        let heading = job.heading(inBranchGroup: grouped)
        let showsBranch = !grouped && job.submittedTitle != nil
        // Let AppKit choose the selected foreground in both appearances.
        let metadata: HierarchicalShapeStyle = model.selectedJobID == job.id ? .primary : .secondary
        return VStack(alignment: .leading, spacing: 3) {
            Text(verbatim: heading.headline)
                .fontWeight(.semibold).lineLimit(1)
                .truncationMode(job.submittedTitle == nil ? .middle : .tail)
                .help(!grouped && job.submittedTitle == nil ? job.gitBranch : heading.headline)
            if let detail = heading.detail {
                HStack(spacing: 4) {
                    if showsBranch {
                        Image(systemName: "arrow.triangle.branch").font(.caption).accessibilityHidden(true)
                    }
                    Text(verbatim: detail).lineLimit(1).truncationMode(.middle)
                        .help(showsBranch ? job.gitBranch : detail)
                }
                .font(.callout).foregroundStyle(metadata)
            }
            HStack(spacing: 6) {
                if job.phase != .queued && job.phase != .running {
                    StateBadge(job: job).fixedSize()
                }
                Text(verbatim: job.reference).monospaced().lineLimit(1)
                    .truncationMode(.middle).layoutPriority(1)
                if job.showsSequence, let number = job.sequenceLabel {
                    Text(number).font(.caption2)
                }
                if let input = job.inputLabel { Text(input).fontWeight(.medium) }
                ViewThatFits(in: .horizontal) {
                    Text(job.shortCommit).monospaced().fixedSize()
                    Color.clear.frame(width: 0, height: 0)
                }
                Spacer(minLength: 0)
                Text(timing).monospacedDigit().fixedSize()
            }
            .font(.caption).foregroundStyle(metadata).lineLimit(1)
        }
        .accessibilityElement(children: .combine)
        .accessibilityLabel(Display.accessibilityLabel(for: job, timing: timing))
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
    @Environment(\.backgroundProminence) private var prominence

    var body: some View {
        let label = Display.label(for: job.state)
        Text(label.prefix(1).uppercased() + label.dropFirst())
            .font(.caption.weight(.medium)).foregroundStyle(.primary)
            .padding(.horizontal, 6).padding(.vertical, 2)
            .background {
                let shape = RoundedRectangle(cornerRadius: 4)
                if prominence == .increased {
                    shape.strokeBorder(.foreground.opacity(0.55))
                } else {
                    shape.fill(tint.opacity(0.2))
                }
            }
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
        .task(id: job.id) {
            // Let arrow-key repeats settle before launching another CLI.
            guard output == .loading else { return }
            try? await Task.sleep(for: .milliseconds(90))
            if !Task.isCancelled { await model.loadOutputIfNeeded(for: job.id) }
        }
    }

    private func summary(now: Date) -> some View {
        let heading = job.heading()
        let title = job.title
        let command = [title.headline, title.detail].compactMap { $0 }.joined(separator: " · ")
        return VStack(alignment: .leading, spacing: 5) {
            HStack(alignment: .firstTextBaseline, spacing: 8) {
                Text(verbatim: heading.headline).font(.title3.bold())
                    .lineLimit(2).truncationMode(job.submittedTitle == nil ? .middle : .tail)
                    .help(job.submittedTitle ?? job.gitBranch)
                    .textSelection(.enabled)
                Spacer(minLength: 0)
                if model.canCancel(job) {
                    let cancel = model.cancelAction(for: job)
                    Button("Cancel Job", role: .destructive) { Task { await cancel() } }
                        .disabled(model.actionInFlight)
                        .accessibilityIdentifier("cancel-job")
                }
            }
            HStack(spacing: 5) {
                if job.submittedTitle != nil {
                    Image(systemName: "arrow.triangle.branch").font(.caption).accessibilityHidden(true)
                    Text(verbatim: job.branchLabel).truncationMode(.middle).help(job.gitBranch)
                    Text("·")
                }
                Text(verbatim: command).truncationMode(.middle).help(command)
            }
            .font(.callout).foregroundStyle(.secondary).lineLimit(1)
            if let purpose = job.purpose {
                Text(verbatim: purpose).lineLimit(2).help(purpose).textSelection(.enabled)
                    .accessibilityIdentifier("job-purpose")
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
        return Display.detailTiming(for: job, fetchedAt: fetched, now: now)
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
                    field("Branch", job.gitBranch)
                    field("Commit", job.commit, monospaced: true)
                    field("Worktree", job.sourcePath)
                    if let purpose = job.purpose { field("Description", purpose) }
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
