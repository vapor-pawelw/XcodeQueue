import SwiftUI
import XQCore

struct BuilderHeader: View {
    let builder: BuilderStatus
    let safety: EditSafety
    let paused: Bool
    @Environment(\.colorScheme) private var colorScheme

    var body: some View {
        if case .blocked(let diagnostic) = safety {
            Notice(.failure, title: "Builder blocked. Do not edit the checkout.",
                   details: diagnostic?.detailText, detailsID: "builder-diagnostic-details",
                   detailsContext: "builder diagnostic")
                .padding(.horizontal, 12)
                .padding(.top, 8)
        } else {
            statusLine
        }
    }

    private var statusLine: some View {
        Label {
            VStack(alignment: .leading, spacing: 2) {
                Text(headline(safety)).font(.callout.weight(.medium))
                if let detail = detail(safety) {
                    Text(detail).font(.caption).foregroundStyle(.secondary)
                }
            }
        } icon: {
            Image(systemName: icon(safety)).foregroundStyle(tint(safety))
        }
        .padding(.horizontal, 14)
        .padding(.vertical, 6)
        .frame(maxWidth: .infinity, alignment: .leading)
        .accessibilityElement(children: .combine)
        .overlay(alignment: .bottom) { Divider() }
    }

    private func headline(_ safety: EditSafety) -> String {
        switch safety {
        case .notPaused: "Ready for jobs"
        case .busy where paused: "Build in progress · Queue paused"
        case .stopping where paused, .restoring where paused: "\(safety.headline) · Queue paused"
        default: safety.headline
        }
    }

    private func detail(_ safety: EditSafety) -> String? {
        switch safety {
        case .notPaused:
            builder.mode == .mainWorktree ? "Pause before editing the main worktree." : nil
        case .busy(_, .running), .safeToEdit: nil
        default: safety.detail
        }
    }

    private func icon(_ safety: EditSafety) -> String {
        switch safety {
        case .blocked: "exclamationmark.octagon.fill"
        case .stopping: "stop.circle.fill"
        case .restoring: "arrow.triangle.2.circlepath"
        case .busy: "hammer"
        case .notPaused: "tray"
        case .awaitingVerification: "questionmark.circle"
        case .safeToEdit: "checkmark.seal.fill"
        }
    }

    private func tint(_ safety: EditSafety) -> Color {
        switch safety {
        case .stopping, .restoring, .awaitingVerification: NoticeLevel.warning.tint(in: colorScheme)
        case .safeToEdit: .green
        default: .secondary
        }
    }
}
