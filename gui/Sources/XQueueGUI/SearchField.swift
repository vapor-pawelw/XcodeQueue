import AppKit
import SwiftUI

/// Keep both search fields in the pane they affect. A toolbar search would
/// compete with Find in Output for Command-F.
struct SearchField: NSViewRepresentable {
    let label: String
    let identifier: String
    @Binding var text: String
    var focusRequest = 0
    var offersDiagnostics = false
    let submit: (_ backwards: Bool) -> Void
    let cancel: () -> Void

    func makeCoordinator() -> Coordinator { Coordinator(self) }

    func makeNSView(context: Context) -> NSSearchField {
        let field = NSSearchField()
        field.placeholderString = label
        field.setAccessibilityLabel(label)
        field.setAccessibilityIdentifier(identifier)
        field.setContentCompressionResistancePriority(.defaultLow, for: .horizontal)
        field.setContentHuggingPriority(.defaultLow, for: .horizontal)
        field.maximumRecents = 0
        field.sendsSearchStringImmediately = true
        field.delegate = context.coordinator
        field.target = context.coordinator
        field.action = #selector(Coordinator.changed(_:))
        if offersDiagnostics {
            let menu = NSMenu()
            for (title, term) in [("Find Errors", "error:"), ("Find Warnings", "warning:")] {
                let item = menu.addItem(withTitle: title, action: #selector(Coordinator.choose(_:)), keyEquivalent: "")
                item.target = context.coordinator
                item.representedObject = term
            }
            field.searchMenuTemplate = menu
        }
        return field
    }

    func updateNSView(_ field: NSSearchField, context: Context) {
        let coordinator = context.coordinator
        coordinator.parent = self
        if field.stringValue != text { field.stringValue = text }
        guard coordinator.focusRequest != focusRequest else { return }
        coordinator.focusRequest = focusRequest
        // The first update happens before the new field has joined the window.
        Task { @MainActor [weak field] in field?.selectText(nil) }
    }

    @MainActor
    final class Coordinator: NSObject, NSSearchFieldDelegate {
        var parent: SearchField
        var focusRequest = 0

        init(_ parent: SearchField) { self.parent = parent }

        @objc func changed(_ field: NSSearchField) {
            if parent.text != field.stringValue { parent.text = field.stringValue }
        }

        @objc func choose(_ item: NSMenuItem) {
            if let term = item.representedObject as? String { parent.text = term }
        }

        func control(_ control: NSControl, textView: NSTextView, doCommandBy selector: Selector) -> Bool {
            switch selector {
            case #selector(NSResponder.insertNewline(_:)):
                parent.submit(NSApp.currentEvent?.modifierFlags.contains(.shift) == true)
            case #selector(NSResponder.cancelOperation(_:)):
                parent.cancel()
            default:
                return false
            }
            return true
        }
    }
}
