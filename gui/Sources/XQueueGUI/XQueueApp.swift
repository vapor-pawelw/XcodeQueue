import AppKit
import SwiftUI
import XQCore

final class AppDelegate: NSObject, NSApplicationDelegate {
    func applicationDidFinishLaunching(_ notification: Notification) {
        // Lets the executable run as a regular windowed app when launched from SwiftPM.
        NSApp.setActivationPolicy(.regular)
        NSApp.activate(ignoringOtherApps: true)
    }
    func applicationShouldTerminateAfterLastWindowClosed(_ sender: NSApplication) -> Bool { true }
}

@main
struct XQueueApp: App {
    @NSApplicationDelegateAdaptor(AppDelegate.self) private var delegate
    @State private var model = QueueViewModel(settings: .resolve())
    @State private var terminal = TerminalCommandModel()
    @State private var setupPresentation: SetupPresentation?
    @State private var settingsPresented = false

    var body: some Scene {
        // The entire app shares one queue, selection, and set of confirmations.
        Window("XcodeQueue", id: "queue") {
            ContentView(model: model, terminal: terminal,
                        setupPresentation: $setupPresentation, settingsPresented: $settingsPresented)
                .frame(minWidth: 860, minHeight: 540)
                .task { model.startPolling() }
        }
        .commands { QueueCommands() }
        Settings {
            SettingsView(model: model, terminal: terminal)
                .disabled(setupPresentation != nil || !model.canSwitchRepository || terminal.isWorking)
                .onAppear { settingsPresented = true }
                .onDisappear { settingsPresented = false }
        }
    }
}

private struct QueueCommands: Commands {
    @FocusedValue(\.queueForRefresh) private var model
    @FocusedValue(\.repositoryActions) private var repositories
    @FocusedValue(\.diagnosticReport) private var showReport

    var body: some Commands {
        CommandGroup(replacing: .newItem) {
            RepositoryMenuItems(actions: repositories, shortcut: KeyboardShortcut("o"))
        }
        CommandGroup(replacing: .help) {
            DiagnosticReportItem(show: showReport)
        }
        CommandGroup(after: .toolbar) {
            Button("Refresh Queue") {
                if let model { Task { await model.refresh() } }
            }
            .keyboardShortcut("r")
            .disabled(model == nil)
        }
    }
}

private struct QueueRefreshKey: FocusedValueKey {
    typealias Value = QueueViewModel
}

private struct RepositoryActionsKey: FocusedValueKey {
    typealias Value = RepositoryActions
}

private struct DiagnosticReportKey: FocusedValueKey {
    typealias Value = () -> Void
}

extension FocusedValues {
    var diagnosticReport: (() -> Void)? {
        get { self[DiagnosticReportKey.self] }
        set { self[DiagnosticReportKey.self] = newValue }
    }

    var repositoryActions: RepositoryActions? {
        get { self[RepositoryActionsKey.self] }
        set { self[RepositoryActionsKey.self] = newValue }
    }

    var queueForRefresh: QueueViewModel? {
        get { self[QueueRefreshKey.self] }
        set { self[QueueRefreshKey.self] = newValue }
    }
}

struct RepositoryActions {
    let recent: [RecentRepository]
    let choose: () -> Void
    let open: (String) -> Void
    let clear: () -> Void
}

/// File owns the keyboard shortcut. More offers the same choices in the queue.
struct RepositoryMenuItems: View {
    let actions: RepositoryActions?
    var shortcut: KeyboardShortcut?

    var body: some View {
        Button("Open Repository…") { actions?.choose() }
            .keyboardShortcut(shortcut)
            .accessibilityIdentifier("open-repository")
            .disabled(actions == nil)
        Menu("Open Recent") {
            ForEach(actions?.recent ?? []) { item in
                Button(item.title) { actions?.open(item.path) }
                    .help(item.path)
                    .disabled(item.isCurrent)
            }
            Divider()
            Button("Clear Menu") { actions?.clear() }
                .accessibilityIdentifier("clear-recent-repositories")
        }
        .accessibilityIdentifier("open-recent")
        .disabled(actions?.recent.isEmpty ?? true)
    }
}
