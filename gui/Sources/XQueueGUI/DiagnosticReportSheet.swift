import SwiftUI
import XQCore

struct DiagnosticReportItem: View {
    let show: (() -> Void)?

    var body: some View {
        Button("Diagnostic Report…") { show?() }
            .disabled(show == nil)
            .accessibilityIdentifier("diagnostic-report")
    }
}

/// A frozen preview. Queue polls do not change what the user is about to copy.
struct DiagnosticReportSheet: View {
    let model: QueueViewModel
    let terminal: TerminalCommandStatus
    @Environment(\.dismiss) private var dismiss
    @State private var report: String?
    @State private var failed = false
    @State private var copied: Bool?

    var body: some View {
        VStack(alignment: .leading, spacing: 12) {
            Text("Diagnostic report").font(.title2.weight(.semibold))
            Text("Review the versions, queue state and process checks before sharing. The report excludes paths, commands, logs and tokens.")
                .foregroundStyle(.secondary)
                .fixedSize(horizontal: false, vertical: true)
            Group {
                if let report {
                    ScrollView {
                        Text(verbatim: report)
                            .font(.system(.callout, design: .monospaced))
                            .textSelection(.enabled)
                            .frame(maxWidth: .infinity, alignment: .leading)
                            .padding(12)
                            .accessibilityIdentifier("diagnostic-report-preview")
                    }
                } else if failed {
                    Text("Couldn’t prepare this report. Close it and try again.")
                } else {
                    ProgressView("Reading diagnostics…")
                        .controlSize(.small)
                }
            }
            .frame(maxWidth: .infinity, maxHeight: .infinity)
            .background(.background, in: RoundedRectangle(cornerRadius: 8))
            .overlay { RoundedRectangle(cornerRadius: 8).strokeBorder(.quaternary) }
            HStack {
                if copied == true {
                    Label("Copied to clipboard", systemImage: "checkmark.circle")
                        .accessibilityIdentifier("diagnostic-report-copied")
                } else if copied == false {
                    Label("Couldn’t copy the report", systemImage: "exclamationmark.triangle")
                } else {
                    Text("Nothing is sent automatically.").foregroundStyle(.secondary)
                }
                Spacer()
                Button("Close") { dismiss() }
                    .keyboardShortcut(.cancelAction)
                    .accessibilityIdentifier("close-diagnostic-report")
                Button("Copy Report") {
                    if let report { copied = Pasteboard.copy(report) }
                }
                .keyboardShortcut(.defaultAction)
                .disabled(report == nil)
                .accessibilityIdentifier("copy-diagnostic-report")
            }
        }
        .padding(20)
        .frame(width: 560, height: 420)
        .task {
            do {
                report = try await model.diagnosticReport(terminal: terminal)
            } catch {
                if !Task.isCancelled { failed = true }
            }
        }
    }
}
