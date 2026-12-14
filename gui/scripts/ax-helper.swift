// Accessibility driver for the native smoke scripts. Finds a control by its
// accessibility identifier in the app's first window (sheets included) and acts
// on it through the Accessibility API directly.
//
// usage: ax-helper PID IDENTIFIER ACTION
//   ACTION: click | exists | enabled | value | set:TEXT | select | menu:ITEM | vscroll | vscroll:POSITION
//   ax-helper PID - size:WIDTH,HEIGHT        resizes the first window
//   ax-helper PID - window-id                returns the largest on-screen window owned by PID
// Prints ok, yes, notfound, nowindow, or the attribute value.
import ApplicationServices
import Foundation

let args = CommandLine.arguments
guard args.count >= 4, let pid = Int32(args[1]) else { print("error"); exit(2) }
let ident = args[2], action = args[3]

func attribute(_ element: AXUIElement, _ name: String) -> CFTypeRef? {
    var value: CFTypeRef?
    return AXUIElementCopyAttributeValue(element, name as CFString, &value) == .success ? value : nil
}

func find(_ element: AXUIElement, where match: (AXUIElement) -> Bool, depth: Int = 0) -> AXUIElement? {
    if depth > 40 { return nil }
    if match(element) { return element }
    for key in ["AXChildren", "AXSheets"] {
        for child in attribute(element, key) as? [AXUIElement] ?? [] {
            if let found = find(child, where: match, depth: depth + 1) { return found }
        }
    }
    return nil
}

if action == "window-id" {
    let windows = CGWindowListCopyWindowInfo([.optionOnScreenOnly, .excludeDesktopElements],
                                              kCGNullWindowID) as? [[String: Any]] ?? []
    let owned = windows.filter {
        ($0[kCGWindowOwnerPID as String] as? Int32) == pid && ($0[kCGWindowLayer as String] as? Int) == 0
    }
    func area(_ window: [String: Any]) -> Double {
        let frame = window[kCGWindowBounds as String] as? [String: Double]
        return (frame?["Width"] ?? 0) * (frame?["Height"] ?? 0)
    }
    guard let largest = owned.max(by: { area($0) < area($1) }),
          let id = largest[kCGWindowNumber as String] as? Int else { print("nowindow"); exit(0) }
    print(id); exit(0)
}

let app = AXUIElementCreateApplication(pid)
guard let window = (attribute(app, "AXWindows") as? [AXUIElement])?.first else { print("nowindow"); exit(0) }

if action.hasPrefix("size:") {
    let parts = action.dropFirst(5).split(separator: ",", omittingEmptySubsequences: false)
    guard parts.count == 2, let width = Double(parts[0]), let height = Double(parts[1]),
          width.isFinite, height.isFinite, width > 0, height > 0 else { print("error"); exit(2) }
    var size = CGSize(width: width, height: height)
    guard let value = AXValueCreate(.cgSize, &size),
          AXUIElementSetAttributeValue(window, "AXSize" as CFString, value) == .success
    else { print("error"); exit(2) }
    print("ok"); exit(0)
}
guard let element = find(window, where: { attribute($0, "AXIdentifier") as? String == ident }) else {
    print("notfound"); exit(0)
}
func press(_ e: AXUIElement) -> Bool { AXUIElementPerformAction(e, "AXPress" as CFString) == .success }

switch action {
case "exists": print("yes")
case "click": print(press(element) ? "ok" : "error")
case "select":
    var row = element
    for _ in 0..<8 {
        if attribute(row, "AXRole") as? String == "AXRow" {
            let result = AXUIElementSetAttributeValue(row, "AXSelected" as CFString, kCFBooleanTrue)
            print(result == .success ? "ok" : "error"); exit(0)
        }
        guard let parent = attribute(row, "AXParent"),
              CFGetTypeID(parent) == AXUIElementGetTypeID() else { break }
        row = parent as! AXUIElement
    }
    print("error")
case "enabled": print((attribute(element, "AXEnabled") as? Bool) == false ? "false" : "true")
case "value": print(attribute(element, "AXValue").map { "\($0)" } ?? "")
default:
    if action == "vscroll" || action.hasPrefix("vscroll:") {
        guard let scrollbar = find(element, where: {
            attribute($0, "AXRole") as? String == "AXScrollBar"
                && attribute($0, "AXOrientation") as? String == "AXVerticalOrientation"
        }) else { print("notfound"); exit(0) }
        if action == "vscroll" {
            print(attribute(scrollbar, "AXValue").map { "\($0)" } ?? "")
        } else {
            guard let position = Double(action.dropFirst(8)), (0...1).contains(position) else { print("error"); exit(2) }
            let result = AXUIElementSetAttributeValue(scrollbar, "AXValue" as CFString, NSNumber(value: position))
            print(result == .success ? "ok" : "error")
        }
    } else if action.hasPrefix("set:") {
        let ok = AXUIElementSetAttributeValue(element, "AXValue" as CFString, String(action.dropFirst(4)) as CFString) == .success
        print(ok ? "ok" : "error")
    } else if action.hasPrefix("menu:") {
        let title = String(action.dropFirst(5))
        guard press(element) else { print("error"); exit(0) }
        Thread.sleep(forTimeInterval: 0.4)
        let item = find(element, where: {
            attribute($0, "AXRole") as? String == "AXMenuItem" && attribute($0, "AXTitle") as? String == title
        })
        print(item.map { press($0) ? "ok" : "error" } ?? "notfound")
    } else { print("error") }
}
