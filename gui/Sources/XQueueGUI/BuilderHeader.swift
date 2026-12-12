import SwiftUI
import XQCore

struct BuilderHeader: View {
    let builder: BuilderStatus
    let safety: EditSafety
    let paused: Bool
    let slots: [BuilderSlotStatus]?
    let dispatchHeld: Bool
    @Environment(\.colorScheme) private var colorScheme

    var body: some View {
        if let slots {
            poolStatus(slots)
        } else if case .blocked(let diagnostic) = safety {
            Notice(.failure, title: "Builder blocked. Do not edit the checkout.",
                   details: diagnostic?.detailText, detailsID: "builder-diagnostic-details",
                   detailsContext: "builder diagnostic")
                .padding(.horizontal, 12)
                .padding(.top, 8)
        } else {
            statusLine
        }
    }

    private func poolStatus(_ slots: [BuilderSlotStatus]) -> some View {
        let pool = BuilderPoolPresentation(builder: builder, slots: slots, safety: safety,
                                           paused: paused, dispatchHeld: dispatchHeld)
        return VStack(alignment: .leading, spacing: 4) {
            HStack(spacing: 14) {
                ForEach(slots) { slot in
                    slotStatus(slot)
                }
                Spacer(minLength: 0)
                if let state = pool.state {
                    Text(state).font(.callout.weight(.medium)).foregroundStyle(tint(safety))
                        .lineLimit(1)
                        .accessibilityIdentifier("pool-state")
                }
                NoticeDetails(text: pool.details, identifier: "pool-details",
                              context: "builder pool", title: "Builder pool details")
                    .controlSize(.small)
            }
            if !pool.reasons.isEmpty {
                HStack(spacing: 12) {
                    ForEach(pool.reasons.indices, id: \.self) { i in
                        Text(verbatim: pool.reasons[i]).lineLimit(1)
                    }
                }
                .font(.caption).foregroundStyle(.secondary)
            }
        }
        .padding(.horizontal, 14)
        .padding(.vertical, 6)
        .frame(maxWidth: .infinity, alignment: .leading)
        .overlay(alignment: .bottom) { Divider() }
    }

    private func slotStatus(_ slot: BuilderSlotStatus) -> some View {
        let fault = slot.health != .healthy || slot.blockReason != nil
        let unverified = !slot.checkoutVerified && slot.activeJobId == nil
        let symbol = fault ? "exclamationmark.octagon.fill" : unverified ? "questionmark.circle"
            : slot.activeJobId == nil ? "circle" : "hammer.fill"
        let color = fault || unverified ? NoticeLevel.warning.tint(in: colorScheme) : Color.secondary
        return HStack(spacing: 5) {
            Image(systemName: symbol).foregroundStyle(color).accessibilityHidden(true)
            Text(slot.id).foregroundStyle(.secondary)
            Text(slot.shortState).fontWeight(.medium)
        }
        .font(.callout)
        .lineLimit(1)
        .accessibilityElement(children: .combine)
        .accessibilityLabel("\(slot.id), \(slot.shortState)\(fault || unverified ? "" : ", healthy")")
        .accessibilityIdentifier("pool-\(slot.id)")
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
        case .poolBusy where paused, .poolDegraded where paused: "\(safety.headline) · Queue paused"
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
        case .busy, .poolBusy: "hammer"
        case .poolDegraded: "exclamationmark.triangle.fill"
        case .notPaused: "tray"
        case .awaitingVerification: "questionmark.circle"
        case .safeToEdit: "checkmark.seal.fill"
        }
    }

    private func tint(_ safety: EditSafety) -> Color {
        switch safety {
        case .blocked: NoticeLevel.failure.tint(in: colorScheme)
        case .poolDegraded, .stopping, .restoring, .awaitingVerification: NoticeLevel.warning.tint(in: colorScheme)
        case .safeToEdit: .green
        default: .secondary
        }
    }
}
