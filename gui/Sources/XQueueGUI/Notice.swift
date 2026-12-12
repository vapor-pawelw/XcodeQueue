import SwiftUI

enum NoticeLevel {
    case information, warning, failure

    var symbol: String {
        switch self {
        case .information: "info.circle"
        case .warning: "exclamationmark.triangle.fill"
        case .failure: "xmark.octagon.fill"
        }
    }

    func tint(in scheme: ColorScheme) -> Color {
        switch self {
        case .information: .secondary
        case .warning: scheme == .dark ? .orange : Color(red: 0.58, green: 0.32, blue: 0.04)
        case .failure: .red
        }
    }
}

/// A short notice with optional recovery actions and a separately readable
/// diagnostic. Keeping the full text in the popover gives the log its space.
struct Notice<Actions: View>: View {
    let level: NoticeLevel
    let title: String
    let message: String?
    let details: String?
    let detailsID: String
    let detailsContext: String
    @ViewBuilder let actions: () -> Actions
    @Environment(\.colorScheme) private var colorScheme

    init(_ level: NoticeLevel, title: String, message: String? = nil,
         details: String? = nil, detailsID: String = "diagnostic-details",
         detailsContext: String = "queue diagnostic",
         @ViewBuilder actions: @escaping () -> Actions = { EmptyView() }) {
        self.level = level
        self.title = title
        self.message = message
        self.details = details
        self.detailsID = detailsID
        self.detailsContext = detailsContext
        self.actions = actions
    }

    var body: some View {
        let tint = level.tint(in: colorScheme)
        HStack(spacing: 10) {
            Image(systemName: level.symbol).foregroundStyle(tint).accessibilityHidden(true)
            VStack(alignment: .leading, spacing: 3) {
                Text(title).font(.callout.weight(.semibold))
                    .lineLimit(2).textSelection(.enabled)
                if let message {
                    Text(message).font(.caption).foregroundStyle(.secondary)
                }
            }
            Spacer(minLength: 0)
            if let details { NoticeDetails(text: details, identifier: detailsID, context: detailsContext) }
            actions()
        }
        .padding(.horizontal, 10)
        .padding(.vertical, 8)
        .background(tint.opacity(0.10), in: RoundedRectangle(cornerRadius: 7))
        .accessibilityElement(children: .contain)
    }
}

struct NoticeDetails: View {
    let text: String
    let identifier: String
    let context: String
    var title = "Diagnostic details"
    @State private var showsDetails = false

    var body: some View {
        Button("Details…") { showsDetails.toggle() }
            .accessibilityLabel("Show \(context) details")
            .accessibilityIdentifier(identifier)
            .popover(isPresented: $showsDetails) {
                VStack(alignment: .leading, spacing: 10) {
                    Text(title).font(.headline)
                    ScrollView {
                        Text(verbatim: text).font(.caption.monospaced())
                            .textSelection(.enabled)
                            .frame(maxWidth: .infinity, alignment: .leading)
                    }
                    .frame(maxHeight: 220)
                    Button("Copy Details") { Pasteboard.copy(text) }
                        .accessibilityLabel("Copy \(context) details")
                        .accessibilityIdentifier("copy-\(identifier)")
                }
                .frame(width: 440)
                .padding()
            }
    }
}
