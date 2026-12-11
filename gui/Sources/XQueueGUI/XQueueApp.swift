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

    var body: some Scene {
        WindowGroup("XcodeQueue") {
            ContentView(model: model, terminal: terminal)
                .frame(minWidth: 860, minHeight: 540)
                .task { model.startPolling() }
        }
        .commands { QueueRefreshCommands() }
        Settings {
            SettingsView(model: model, terminal: terminal)
        }
    }
}

private struct QueueRefreshCommands: Commands {
    @FocusedValue(\.queueForRefresh) private var model

    var body: some Commands {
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

extension FocusedValues {
    var queueForRefresh: QueueViewModel? {
        get { self[QueueRefreshKey.self] }
        set { self[QueueRefreshKey.self] = newValue }
    }
}
