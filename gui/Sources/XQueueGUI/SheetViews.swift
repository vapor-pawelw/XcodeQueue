import AppKit
import SwiftUI
import XQCore

struct SettingsView: View {
    let model: QueueViewModel
    @Environment(\.dismiss) private var dismiss
    @State private var draft: GUISettings

    init(model: QueueViewModel) {
        self.model = model
        _draft = State(initialValue: model.settings)
    }

    var body: some View {
        Form {
            Section {
                PathField(title: "xq executable", path: $draft.cliPath, chooseFiles: true)
                PathField(title: "Repository", path: $draft.repositoryPath, chooseFiles: false)
            } footer: {
                Text("xq runs inside the repository folder with an argument array and no shell. This app only reads status and sends cancel, pause and resume through it.")
                    .foregroundStyle(.secondary)
            }
        }
        .formStyle(.grouped)
        .frame(width: 560)
        .padding(.bottom, 8)
        HStack {
            Spacer()
            Button("Cancel", role: .cancel) { dismiss() }.keyboardShortcut(.cancelAction)
            Button("Save") {
                draft.save()
                model.updateSettings(draft)
                dismiss()
            }.keyboardShortcut(.defaultAction)
        }.padding([.horizontal, .bottom])
    }
}

struct PathField: View {
    let title: String
    @Binding var path: String
    let chooseFiles: Bool

    var body: some View {
        HStack {
            TextField(title, text: $path).textFieldStyle(.roundedBorder)
            Button("Choose…") {
                let panel = NSOpenPanel()
                panel.canChooseFiles = chooseFiles
                panel.canChooseDirectories = !chooseFiles
                panel.allowsMultipleSelection = false
                if panel.runModal() == .OK, let url = panel.url { path = url.path }
            }
        }
    }
}

struct CleanupSheet: View {
    let model: QueueViewModel

    var body: some View {
        VStack(alignment: .leading, spacing: 12) {
            Text("Clean dedicated builder").font(.title3.bold())
            switch model.cleanup {
            case .idle: EmptyView()
            case .previewing: ProgressView("Computing preview…")
            case .applying: ProgressView("Cleaning…")
            case .failed(let message):
                Text(message).foregroundStyle(.red).textSelection(.enabled)
                HStack { Spacer(); Button("Close") { model.dismissCleanup() } }
            case .preview(let report):
                Text("Nothing has been deleted. Applying removes only these XcodeQueue-owned items and keeps queue history, logs, the builder checkout and shared caches.")
                    .foregroundStyle(.secondary)
                ReportList(report: report)
                Text("Estimated space to free: \(Display.bytes(report.estimatedBytes))").bold()
                HStack {
                    Spacer()
                    Button("Cancel", role: .cancel) { model.dismissCleanup() }.keyboardShortcut(.cancelAction)
                    Button("Delete \(Display.bytes(report.estimatedBytes))…", role: .destructive) {
                        Task { await model.confirmCleanup() }
                    }
                    .disabled(report.entries.isEmpty || model.cleanupUnavailableReason != nil)
                }
                if let reason = model.cleanupUnavailableReason {
                    Text(reason).font(.caption).foregroundStyle(.orange)
                }
            case .finished(let report):
                Label("Cleanup finished", systemImage: report.failures.isEmpty ? "checkmark.circle.fill" : "exclamationmark.triangle.fill")
                ReportList(report: report)
                HStack { Spacer(); Button("Done") { model.dismissCleanup() }.keyboardShortcut(.defaultAction) }
            }
        }
        .padding()
        .frame(width: 560)
    }
}

struct ReportList: View {
    let report: CleanReport
    var body: some View {
        List {
            ForEach(report.entries) { entry in
                HStack {
                    VStack(alignment: .leading) {
                        Text(entry.path).font(.caption.monospaced()).lineLimit(1).truncationMode(.middle)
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
