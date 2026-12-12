import AppKit
import SwiftUI
import XQCore

struct SettingsView: View {
    let model: QueueViewModel
    let terminal: TerminalCommandModel
    @Environment(\.dismiss) private var dismiss
    @State private var draft: GUISettings

    init(model: QueueViewModel, terminal: TerminalCommandModel) {
        self.model = model
        self.terminal = terminal
        _draft = State(initialValue: model.settings)
    }

    var body: some View {
        VStack(spacing: 0) {
            form
            Divider()
            HStack {
                Spacer()
                Button("Cancel", role: .cancel) { dismiss() }.keyboardShortcut(.cancelAction)
                Button("Save") {
                    model.updateSettings(draft.save(replacing: model.settings))
                    dismiss()
                }.keyboardShortcut(.defaultAction)
            }
            .padding()
        }
        .frame(width: 560, height: 440)
        .onAppear {
            draft = model.settings
            terminal.refresh()
        }
    }

    private var form: some View {
        Form {
            if let notice = draft.cliNotice {
                Section {
                    Label(notice, systemImage: "arrow.uturn.backward.circle.fill")
                        .foregroundStyle(.orange).textSelection(.enabled)
                    if let previous = draft.previousCLIPath {
                        // An earlier version's automatic choice: switching is deliberate either way.
                        HStack {
                            Button("Use \(previous)") { draft.useCustomCLI(previous) }
                            Button("Keep the Bundled xq") { draft.useDefaultCLI() }
                        }
                    }
                }
            }
            Section {
                RepositoryField(path: $draft.repositoryPath)
            } header: {
                Text("Repository or worktree")
            } footer: {
                Text("Save to switch the queue this app displays.")
                    .font(.caption).foregroundStyle(.secondary)
            }
            Section {
                TerminalStatusLine(status: terminal.status, text: terminal.summary)
                if terminal.status.canRepair {
                    Button(terminal.actionTitle) { [reviewed = terminal.status] in
                        Task { await terminal.install(reviewed: reviewed) }
                    }
                    .disabled(terminal.isWorking)
                }
                if let outcome = terminal.lastOutcome {
                    ForEach(outcome.changed, id: \.self) { Text("＋ \($0)").font(.caption.monospaced()) }
                    ForEach(outcome.errors + outcome.warnings + (outcome.conflict.map { [$0] } ?? []), id: \.self) {
                        Text($0).font(.caption).foregroundStyle(.orange)
                    }
                }
            } header: {
                Text("Terminal command")
            } footer: {
                Text("Installing or repairing xq for Terminal applies when clicked. XcodeQueue uses its own copy.")
                    .font(.caption).foregroundStyle(.secondary)
            }
            Section {
                DisclosureGroup("Advanced") {
                    ExecutableChooser(
                        path: draft.cliPath, source: draft.cliSource, notice: nil,
                        choose: { draft.useCustomCLI($0) }, useBundled: { draft.useDefaultCLI() })
                }
            }
        }
        .formStyle(.grouped)
    }
}

/// Advanced only: which `xq` the app runs. The default is the copy inside the app.
struct ExecutableChooser: View {
    let path: String
    let source: CLISource
    let notice: String?
    let choose: (String) -> Void
    let useBundled: () -> Void

    var body: some View {
        VStack(alignment: .leading, spacing: 6) {
            Text("xq used by this app").font(.subheadline.bold())
            Text(sourceLabel).font(.caption).foregroundStyle(.secondary)
            if !path.isEmpty {
                Text(path).font(.caption.monospaced()).textSelection(.enabled)
                    .lineLimit(2).truncationMode(.middle)
            }
            if let notice { Text(notice).font(.caption).foregroundStyle(.orange) }
            HStack {
                Button("Choose a Different xq…") {
                    let panel = NSOpenPanel()
                    panel.canChooseFiles = true
                    panel.canChooseDirectories = false
                    panel.allowsMultipleSelection = false
                    if panel.runModal() == .OK, let url = panel.url { choose(url.path) }
                }
                if source == .custom {
                    Button("Use the Bundled xq", action: useBundled)
                }
            }
        }
    }

    private var sourceLabel: String {
        switch source {
        case .bundled: "The copy bundled with the app (default)."
        case .custom: "A custom executable you chose."
        case .launchOverride: "Set by a launch argument or environment variable for this run."
        case .conventional: "Found in a standard location. This build has no bundled copy."
        case .none: "No xq was found. Choose one."
        }
    }
}

struct RepositoryField: View {
    @Binding var path: String
    var identifier = "settings-repository"

    var body: some View {
        HStack {
            TextField("Repository path", text: $path, prompt: Text("Paste a folder path"))
                .labelsHidden()
                .textFieldStyle(.roundedBorder)
                .accessibilityIdentifier(identifier)
            Button("Choose Folder…") {
                if let chosen = Self.pickDirectory() { path = chosen }
            }
            .accessibilityLabel("Choose Repository Folder")
            .accessibilityIdentifier("\(identifier)-picker")
        }
    }

    static func pickDirectory() -> String? {
        let panel = NSOpenPanel()
        panel.canChooseFiles = false
        panel.canChooseDirectories = true
        panel.allowsMultipleSelection = false
        return panel.runModal() == .OK ? panel.url?.path : nil
    }
}

struct CleanupSheet: View {
    let model: QueueViewModel

    var body: some View {
        VStack(alignment: .leading, spacing: 12) {
            Text(model.isPool ? "Clean builder outputs" : "Clean dedicated builder").font(.title3.bold())
            Text(model.settings.repositoryPath)
                .font(.caption.monospaced()).foregroundStyle(.secondary).textSelection(.enabled)
            switch model.cleanup {
            case .idle: EmptyView()
            case .previewing:
                HStack {
                    ProgressView("Computing preview…")
                    Spacer()
                    Button("Cancel", role: .cancel) { model.dismissCleanup() }.keyboardShortcut(.cancelAction)
                }
            case .applying: ProgressView("Cleaning…")
            case .failed(let message):
                Text(message).foregroundStyle(.red).textSelection(.enabled)
                HStack {
                    Spacer()
                    Button("Close") { model.dismissCleanup() }.keyboardShortcut(.cancelAction)
                    Button("Preview Again") { Task { await model.previewCleanup() } }
                        .disabled(model.cleanupUnavailableReason != nil)
                }
            case .preview(let report):
                let session = model.cleanupSessionID
                if !report.entries.isEmpty || !report.failures.isEmpty {
                    Text("Review the paths below. Deleting a directory removes all its contents. Queue history, logs, checkouts and shared caches are kept.")
                        .foregroundStyle(.secondary)
                    ReportList(report: report)
                    Text("Estimated space to free: \(Display.bytes(report.estimatedBytes))").bold()
                }
                if let reason = model.cleanupApplyUnavailableReason {
                    Text(reason).foregroundStyle(.secondary).fixedSize(horizontal: false, vertical: true)
                }
                HStack {
                    Spacer()
                    Button("Cancel", role: .cancel) { model.dismissCleanup() }.keyboardShortcut(.cancelAction)
                    Button("Delete Outputs", role: .destructive) {
                        Task { await model.confirmCleanup(session) }
                    }.disabled(model.cleanupApplyUnavailableReason != nil)
                }
            case .finished(let report):
                if report.failures.isEmpty {
                    Label("Cleanup finished", systemImage: "checkmark.circle.fill")
                } else {
                    Label("Some outputs could not be removed", systemImage: "exclamationmark.triangle.fill")
                        .foregroundStyle(.orange)
                }
                ReportList(report: report)
                if let diagnostic = report.applyDiagnostic {
                    DisclosureGroup("xq diagnostics") {
                        ScrollView { Text(diagnostic).font(.caption.monospaced()).textSelection(.enabled) }
                            .frame(maxHeight: 100)
                    }
                }
                HStack { Spacer(); Button("Done") { model.dismissCleanup() }.keyboardShortcut(.defaultAction) }
            }
        }
        .padding()
        .frame(width: 560)
        .interactiveDismissDisabled(model.cleanup == .applying)
    }
}

struct ReportList: View {
    let report: CleanReport
    var body: some View {
        List {
            ForEach(report.entries) { entry in
                HStack {
                    VStack(alignment: .leading) {
                        Text(entry.path).font(.caption.monospaced()).textSelection(.enabled)
                            .fixedSize(horizontal: false, vertical: true)
                        if let kind = entry.kind { Text(kind).font(.caption2).foregroundStyle(.secondary) }
                    }
                    Spacer()
                    Text(entry.bytes.map(Display.bytes) ?? "").foregroundStyle(.secondary)
                }
            }
            ForEach(report.failures) { failure in
                Label("\(failure.path): \(failure.message)", systemImage: "xmark.octagon").foregroundStyle(.red)
            }
        }
        .frame(minHeight: 120, maxHeight: 220)
    }
}
