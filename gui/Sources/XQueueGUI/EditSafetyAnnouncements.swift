import AppKit
import SwiftUI
import XQCore

/// Announces changes in safety, rather than changes in either job IDs or the
/// text of a diagnostic. Each window keeps its own observation baseline.
struct EditSafetyAnnouncements: NSViewRepresentable {
    let safety: EditSafety?
    let disconnected: Bool

    func makeNSView(context: Context) -> Announcer {
        Announcer()
    }

    func updateNSView(_ view: Announcer, context: Context) {
        view.update(safety: safety, disconnected: disconnected)
    }

    final class Announcer: NSView {
        private enum State {
            case unverified, blocked, degraded, stopping, restoring, safe, disconnected

            init(safety: EditSafety?, disconnected: Bool) {
                if disconnected { self = .disconnected; return }
                switch safety {
                case .blocked: self = .blocked
                case .poolDegraded: self = .degraded
                case .stopping: self = .stopping
                case .restoring: self = .restoring
                case .safeToEdit: self = .safe
                default: self = .unverified
                }
            }

            func announcement(after previous: State) -> (String, NSAccessibilityPriorityLevel)? {
                switch self {
                case .blocked: ("Builder blocked. Do not edit the builder checkout.", .high)
                case .degraded: ("A builder slot is blocked. Pool checkout verification is incomplete.", .high)
                case .stopping: ("Stopping the build. The builder checkout is not safe to edit.", .high)
                case .restoring: ("Restoring the builder checkout.", .medium)
                case .safe: ("The builder checkout is verified safe to edit.", .medium)
                case .disconnected: ("Connection to the queue lost. Edit safety is unverified.", .high)
                case .unverified where previous == .safe: ("The builder checkout is no longer verified safe to edit.", .high)
                case .unverified: nil
                }
            }
        }

        private var previous: State?

        func update(safety: EditSafety?, disconnected: Bool) {
            let current = State(safety: safety, disconnected: disconnected)
            let last = previous
            previous = current
            guard let last, last != current,
                  let window, window.isKeyWindow, NSApp.isActive,
                  let (message, priority) = current.announcement(after: last) else { return }
            NSAccessibility.post(element: window, notification: .announcementRequested,
                                 userInfo: [.announcement: message, .priority: priority.rawValue])
        }
    }
}
