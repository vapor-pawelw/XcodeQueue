import Foundation

extension BuilderSlotStatus {
    /// An active checkout is normally unverified until restoration finishes.
    /// Keep its job visible even if the slot also reports a fault.
    public var shortState: String {
        let fault: String?
        switch health {
        case .blocked: fault = "Blocked"
        case .degraded: fault = "Degraded"
        case .unknown: fault = "Unknown"
        case .healthy: fault = blockReason == nil ? nil : "Blocked"
        }
        let labels = [activeJobId, fault].compactMap { $0 }
        if !labels.isEmpty { return labels.joined(separator: " · ") }
        return checkoutVerified ? "Idle" : "Unverified"
    }

    public var detailText: String {
        var lines = ["\(id) · \(health.rawValue)"]
        if let activeJobId { lines.append("Active job: \(activeJobId)") }
        lines.append(checkoutVerified ? "Checkout verified" : "Checkout not verified")
        if let blockReason { lines.append(blockReason.detailText) }
        lines.append("Worktree: \(path)")
        if let outputDir { lines.append("Output directory: \(outputDir)") }
        return lines.joined(separator: "\n")
    }

    fileprivate var shortReason: String? {
        guard let blockReason else { return nil }
        // Checkout errors often put a long quoted builder path before the
        // actual cause. Keep that context in Details and lead with the cause.
        let message = blockReason.message
        if let range = message.range(of: "\"\(path)\": "), range.upperBound < message.endIndex {
            return "\(id) · \(message[range.upperBound...])"
        }
        return "\(id) · \(message)"
    }
}

/// Keep each reason to one line in the header. The details retain the original
/// CLI text, including hints and paths, without repeating a slot's diagnostic
/// when the queue summary also reports it.
public struct BuilderPoolPresentation {
    public let state: String?
    public let reasons: [String]
    public let details: String

    public init(builder: BuilderStatus, slots: [BuilderSlotStatus], safety: EditSafety, paused: Bool, dispatchHeld: Bool) {
        let condition: String?
        if dispatchHeld {
            condition = "Dispatch held"
        } else {
            switch safety {
            case .blocked: condition = "Pool blocked"
            case .poolDegraded: condition = "Degraded"
            case .stopping: condition = "Stopping"
            case .restoring: condition = "Restoring"
            case .awaitingVerification: condition = "Unverified"
            case .safeToEdit: condition = "Safe to edit"
            case .busy(_, .staging): condition = "Staging"
            case .busy(_, .checkingAssets): condition = "Checking assets"
            default: condition = nil
            }
        }
        state = [paused ? "Paused" : nil, condition].compactMap { $0 }.joined(separator: " · ").nilIfEmpty

        var messages: [String] = []
        var sections = [paused ? "Queue paused" : "Queue not paused"]
        if dispatchHeld { sections.append("Dispatch held across the pool until recovery.") }
        if let reason = builder.blockReason, !slots.contains(where: { $0.blockReason == reason }) {
            messages.append(reason.message)
            sections.append(reason.detailText)
        }
        messages += slots.compactMap(\.shortReason)
        // A fault in slot 2 should be visible before a long healthy slot 1 path.
        sections += slots.filter { $0.blockReason != nil }.map(\.detailText)
        sections += slots.filter { $0.blockReason == nil }.map(\.detailText)
        reasons = messages.map {
            let prefix = $0.prefix(100)
            let line = prefix.split(whereSeparator: \.isWhitespace).joined(separator: " ")
            return prefix.endIndex < $0.endIndex ? line + "…" : line
        }
        details = sections.joined(separator: "\n\n")
    }
}
