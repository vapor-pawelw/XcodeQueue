import AppKit
import SwiftUI
import XQCore

/// Repeating a Find or Jump action can target the same range after the user
/// scrolls. A polling refresh, on the other hand, must never replay it.
struct LogNavigation {
    enum Target { case latest, match, focus }
    let id = UUID()
    let target: Target
}

/// One native text document preserves multi-line selection, Copy and wrapping.
struct LogTextView: NSViewRepresentable {
    let text: String
    let match: NSRange?
    let navigation: LogNavigation?
    @Binding var atLatest: Bool

    func makeNSView(context: Context) -> LogScrollView {
        let view = LogScrollView(frame: .zero)
        view.onFollowingChange = { [binding = $atLatest] in binding.wrappedValue = $0 }
        return view
    }

    func updateNSView(_ view: LogScrollView, context: Context) {
        view.update(text: text, match: match, navigation: navigation)
    }
}

final class LogScrollView: NSScrollView {
    var onFollowingChange: ((Bool) -> Void)?
    private let output = NSTextView(usingTextLayoutManager: false)
    private var displayed = ""
    private var pendingText: String?
    private var match: NSRange?
    private var highlightedLine: NSRange?
    private var pendingNavigation: LogNavigation?
    private var lastRequest: UUID?
    private var viewport = NSSize.zero
    private var following = true
    private var layingOut = false

    override init(frame: NSRect) {
        super.init(frame: frame)
        hasVerticalScroller = true
        drawsBackground = false
        setAccessibilityIdentifier("job-output")
        output.setAccessibilityIdentifier("job-output-text")
        output.setAccessibilityLabel("Captured output")
        output.isEditable = false
        output.isSelectable = true
        output.isRichText = false
        output.drawsBackground = false
        output.font = .monospacedSystemFont(ofSize: NSFont.smallSystemFontSize, weight: .regular)
        output.textColor = .labelColor
        output.textContainerInset = NSSize(width: 8, height: 8)
        output.textContainer?.lineFragmentPadding = 0
        output.textContainer?.widthTracksTextView = true
        output.isHorizontallyResizable = false
        output.isVerticallyResizable = true
        output.autoresizingMask = .width
        output.maxSize = NSSize(width: CGFloat.greatestFiniteMagnitude, height: CGFloat.greatestFiniteMagnitude)
        documentView = output
    }

    required init?(coder: NSCoder) { nil }

    func update(text: String, match: NSRange?, navigation: LogNavigation?) {
        if text != (pendingText ?? displayed) { pendingText = text }
        if self.match != match {
            self.match = match
            needsLayout = true
        }
        if let navigation, navigation.id != lastRequest {
            lastRequest = navigation.id
            pendingNavigation = navigation
        }
        if pendingText != nil || pendingNavigation != nil { needsLayout = true }
    }

    override func layout() {
        layingOut = true
        defer { layingOut = false; updateFollowing() }
        var origin = documentVisibleRect.origin
        super.layout()
        guard contentSize.width > 0, contentSize.height > 0 else { return }
        if pendingText != nil || viewport != contentSize {
            viewport = contentSize
            let anchor = following ? nil : pendingText.flatMap { scrollAnchor(in: $0) }
            if let text = pendingText {
                let selection = LogText.retained(output.selectedRange(), from: displayed, in: text)
                highlight(nil)
                output.string = text
                output.setSelectedRange(selection ?? NSRange(location: 0, length: 0))
                displayed = text
                pendingText = nil
            }
            if let container = output.textContainer { output.layoutManager?.ensureLayout(for: container) }
            if let anchor { origin.y += lineY(at: anchor.index) - anchor.y }
            if following { output.scrollToEndOfDocument(nil) } else { output.scroll(origin) }
        }
        let match = self.match.flatMap { $0.upperBound <= displayed.utf16.count ? $0 : nil }
        highlight(match.map { (displayed as NSString).lineRange(for: $0) })
        guard let request = pendingNavigation else { return }
        pendingNavigation = nil
        switch request.target {
        case .latest:
            output.scrollToEndOfDocument(nil)
        case .match:
            guard let range = match else {
                output.setSelectedRange(NSRange(location: 0, length: 0))
                return
            }
            output.setSelectedRange(range)
            output.scrollRangeToVisible(range)
            output.showFindIndicator(for: range)
        case .focus:
            window?.makeFirstResponder(output)
        }
    }

    /// The native Find indicator fades. A quiet line highlight keeps the match
    /// visible when the search field owns focus, without affecting copied text.
    private func highlight(_ line: NSRange?) {
        guard line != highlightedLine, let layout = output.layoutManager else { return }
        if let old = highlightedLine {
            layout.removeTemporaryAttribute(.backgroundColor, forCharacterRange: old)
        }
        if let line {
            layout.addTemporaryAttribute(.backgroundColor, value: NSColor.findHighlightColor.withAlphaComponent(0.18),
                                         forCharacterRange: line)
        }
        highlightedLine = line
    }

    /// Keep the first visible line at the same height as the tail advances.
    /// If that line has expired, preserve the scroll offset instead.
    private func scrollAnchor(in text: String) -> (index: Int, y: CGFloat)? {
        let point = NSPoint(x: output.textContainerInset.width, y: documentVisibleRect.minY + 4)
        let index = output.characterIndexForInsertion(at: point)
        guard index < displayed.utf16.count else { return nil }
        let range = (displayed as NSString).rangeOfComposedCharacterSequence(at: index)
        guard let retained = LogText.retained(range, from: displayed, in: text) else { return nil }
        return (retained.location, lineY(at: index))
    }

    private func lineY(at index: Int) -> CGFloat {
        guard let layout = output.layoutManager else { return 0 }
        let glyph = layout.glyphIndexForCharacter(at: index)
        return layout.lineFragmentRect(forGlyphAt: glyph, effectiveRange: nil).minY
    }

    override func reflectScrolledClipView(_ clip: NSClipView) {
        super.reflectScrolledClipView(clip)
        // A resize (including opening Find) changes the bounds before layout
        // rewraps the text. Preserve the pre-resize following state until then.
        if !layingOut, clip.bounds.size == viewport { updateFollowing() }
    }

    private func updateFollowing() {
        guard viewport != .zero else { return }
        let atBottom = documentVisibleRect.maxY >= output.bounds.maxY - 2
        guard following != atBottom else { return }
        following = atBottom
        Task { @MainActor [weak self] in
            guard let self else { return }
            onFollowingChange?(following)
        }
    }
}
