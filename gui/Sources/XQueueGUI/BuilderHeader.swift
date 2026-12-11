import SwiftUI
import XQCore

struct BuilderHeader: View {
    let repository: String
    let builder: BuilderStatus
    let safety: EditSafety?
    let paused: Bool

    var body: some View {
        HStack(spacing: 20) {
            Label {
                VStack(alignment: .leading, spacing: 3) {
                    Text(URL(fileURLWithPath: repository).lastPathComponent)
                        .font(.title3.weight(.semibold))
                        .lineLimit(1).truncationMode(.middle)
                    if builder.mode == .mainWorktree {
                        Text("Main worktree builder").font(.caption).foregroundStyle(.secondary)
                            .help(builder.path)
                    }
                }
            } icon: {
                Image(systemName: "folder").font(.title3).foregroundStyle(.secondary)
            }
            .help(repository)
            .accessibilityElement(children: .combine)
            .accessibilityHint(repository)
            Spacer(minLength: 0)
            if let safety {
                Label {
                    VStack(alignment: .leading, spacing: 3) {
                        Text(headline(safety)).font(.callout.weight(.medium))
                        if let detail = detail(safety) {
                            Text(detail).font(.caption).foregroundStyle(.secondary)
                        }
                    }
                } icon: {
                    Image(systemName: icon(safety)).foregroundStyle(tint(safety))
                }
                .accessibilityElement(children: .combine)
                .layoutPriority(1)
            }
        }
        .padding(.horizontal, 16)
        .padding(.vertical, 12)
        .background(.quaternary.opacity(0.35))
        .accessibilityElement(children: .contain)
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
        case .blocked: .red
        case .stopping, .restoring, .awaitingVerification: .orange
        case .safeToEdit: .green
        default: .secondary
        }
    }
}
