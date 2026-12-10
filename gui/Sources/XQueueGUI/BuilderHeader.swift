import SwiftUI
import XQCore

struct BuilderHeader: View {
    let status: QueueStatus
    let safety: EditSafety

    var body: some View {
        HStack(alignment: .top, spacing: 16) {
            HStack(spacing: 10) {
                Image(systemName: icon).font(.title2).foregroundStyle(tint)
                VStack(alignment: .leading, spacing: 2) {
                    Text(safety.headline).font(.headline)
                    if let detail = safety.detail { Text(detail).font(.callout).foregroundStyle(.secondary) }
                }
            }
            Spacer()
            VStack(alignment: .trailing, spacing: 2) {
                HStack(spacing: 6) {
                    Badge(text: status.builder.mode == .mainWorktree ? "Main worktree" : "Dedicated", tint: .secondary)
                    Badge(text: status.paused ? "Paused" : "Running", tint: status.paused ? .orange : .green)
                    Badge(text: status.builder.health == .healthy ? "Healthy" : "Blocked",
                          tint: status.builder.health == .healthy ? .green : .red)
                }
                Text(status.builder.path).font(.caption).foregroundStyle(.secondary)
                    .lineLimit(1).truncationMode(.middle).textSelection(.enabled)
            }
        }
        .padding(12)
        .background(tint.opacity(0.10))
        .accessibilityElement(children: .combine)
    }

    private var icon: String {
        switch safety {
        case .blocked: "exclamationmark.octagon.fill"
        case .stopping: "stop.circle.fill"
        case .restoring: "arrow.triangle.2.circlepath"
        case .busy: "hammer.fill"
        case .notPaused: "tray.full"
        case .awaitingVerification: "questionmark.circle"
        case .safeToEdit: "checkmark.seal.fill"
        }
    }
    private var tint: Color {
        switch safety {
        case .blocked: .red
        case .stopping, .restoring, .awaitingVerification: .orange
        case .busy: .blue
        case .notPaused: .secondary
        case .safeToEdit: .green
        }
    }
}

struct Badge: View {
    let text: String
    let tint: Color
    var body: some View {
        Text(text).font(.caption.weight(.medium))
            .padding(.horizontal, 7).padding(.vertical, 2)
            .background(tint.opacity(0.18), in: Capsule())
    }
}
