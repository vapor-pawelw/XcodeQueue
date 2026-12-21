import AppKit
import Foundation

enum Pasteboard {
    /// Smoke tests set this to a private pasteboard name so a UI test never
    /// touches the user's clipboard. Unset (every normal launch), copy uses the
    /// general pasteboard.
    static let testBoardEnvironmentKey = "XQ_TEST_PASTEBOARD"

    static var board: NSPasteboard {
        if let name = ProcessInfo.processInfo.environment[testBoardEnvironmentKey], !name.isEmpty {
            return NSPasteboard(name: NSPasteboard.Name(name))
        }
        return .general
    }

    @discardableResult
    static func copy(_ text: String) -> Bool {
        let board = board
        board.clearContents()
        return board.setString(text, forType: .string)
    }
}
