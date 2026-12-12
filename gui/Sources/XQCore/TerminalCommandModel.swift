import Foundation
import Observation

/// App-wide view of the Terminal command. Reading is automatic (launch, after
/// setup, when settings open); changing anything is only ever the explicit
/// install or restore action.
@MainActor
@Observable
public final class TerminalCommandModel {
    public private(set) var status: TerminalCommandStatus
    public private(set) var isWorking = false
    public private(set) var lastOutcome: TerminalCommandOutcome?
    private let installer: TerminalCommandInstaller

    public init(installer: TerminalCommandInstaller = TerminalCommandInstaller()) {
        self.installer = installer
        status = installer.inspect()
    }

    /// Read-only.
    public func refresh() {
        guard !isWorking else { return }
        status = installer.inspect()
        if lastOutcome?.status != status { lastOutcome = nil }
    }

    /// Shown in the main window only when XcodeQueue set the command up earlier
    /// and it has since disappeared, gone stale or lost its PATH entry.
    public var needsRestore: Bool { status.needsRestore }

    public var actionTitle: String {
        switch status.command {
        case .notInstalled: "Install Terminal Command"
        case .outdated: "Update Terminal Command"
        case .current:
            if case .notConfigured = status.path {
                status.needsPathCheck ? "Retry Terminal Setup" : "Restore Terminal Command"
            } else if status.needsPathCheck {
                status.checksPathOnly ? "Retry PATH Check" : "Use Existing Terminal Command"
            } else {
                "Reinstall Terminal Command"
            }
        case .missing: "Restore Terminal Command"
        case .conflict, .sourceUnavailable: "Install Terminal Command"
        }
    }

    public var summary: String { status.summary }

    public func install(reviewed: TerminalCommandStatus? = nil) async {
        guard !isWorking else { return }
        isWorking = true
        let outcome = await installer.apply(reviewed: reviewed ?? status)
        lastOutcome = outcome
        status = outcome.status
        isWorking = false
    }
}

extension TerminalCommandStatus {
    /// One plain sentence about the Terminal command, without exposing paths
    /// except where an existing file is the problem.
    public var summary: String {
        switch command {
        case .sourceUnavailable: return "This copy of the app has no xq to install."
        case .notInstalled: return "Not installed. New Terminal windows cannot run xq yet."
        case .missing: return "The Terminal command was removed. The app keeps working with its own xq."
        case .outdated: return "The Terminal command is older than the xq in this app."
        case .conflict(let reason): return reason
        case .current:
            if let startupIssue { return "Installed. \(startupIssue)" }
            if needsPathCheck { return "Installed. PATH has not been verified for these shell settings." }
            switch path {
            case .configured: return "Set up. New Terminal windows can run xq."
            case .notConfigured: return "Installed, but new Terminal windows do not have it first on PATH yet."
            case .blocked(_, let reason): return "Installed, but PATH was not set up. \(reason)"
            case .unsupportedShell(let name): return "Installed. \(name) needs ~/.local/bin added to PATH manually."
            }
        }
    }
}

extension TerminalCommandStatus {
    /// The Terminal row on the setup Choose page. It describes what happens next
    /// to the choice (nothing is written before the confirmation), and keeps
    /// installed, unavailable and conflicting states exactly as they are.
    public func choiceDetail(selected: Bool) -> String {
        let next = "after you click Set Up on the next page"
        let skipped = "Optional. Skipped for now. The app keeps using its own xq."
        switch command {
        case .sourceUnavailable, .conflict:
            return summary
        case .notInstalled:
            return selected
                ? "Available in new Terminal windows \(next)."
                : "Optional. Skipped for now. You can add it later in Settings."
        case .missing:
            return selected
                ? "The Terminal command was removed. It will be restored \(next)."
                : "The Terminal command was removed. \(skipped)"
        case .outdated:
            return selected
                ? "Older than the xq in this app. It will be updated \(next)."
                : "Older than the xq in this app. \(skipped)"
        case .current:
            if needsPathCheck {
                return summary + (selected ? " Setup will try again." : " You can retry in Settings.")
            }
            if startupIssue != nil { return summary }
            switch path {
            case .configured, .unsupportedShell, .blocked: return summary
            case .notConfigured:
                return selected
                    ? "Installed. PATH will be set up for new Terminal windows \(next)."
                    : "Installed, but new Terminal windows do not have it first on PATH yet. \(skipped)"
            }
        }
    }

    /// Whether the row can be a choice at all. Installed and conflicting states
    /// are shown as facts instead of a control that does nothing.
    public var isChoice: Bool { canRepair }
}
