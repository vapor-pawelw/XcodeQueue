import Foundation

public enum SetupPage: Int, CaseIterable, Identifiable, Sendable {
    case locations, queue, agents
    public var id: Int { rawValue }
    public var title: String {
        switch self {
        case .locations: "Locations"
        case .queue: "Queue"
        case .agents: "Agents"
        }
    }
}

public enum PageDirection: Equatable, Sendable { case forward, backward }

/// Turns horizontal scroll-wheel/trackpad events into at most one page change
/// per gesture. It only reports a direction. Moving between pages never runs
/// `xq`; the actions on each page stay behind their own labelled buttons.
///
/// `fingerDeltaX` is the horizontal movement of the fingers after undoing the
/// system's natural-scrolling inversion: negative means the fingers moved left
/// (content follows them), which advances to the next page.
public struct SwipeRecognizer: Sendable {
    public enum Phase: Equatable, Sendable { case began, changed, ended, cancelled, none }

    public struct Event: Sendable {
        public var fingerDeltaX: Double
        public var deltaY: Double
        public var phase: Phase
        /// Inertia after the fingers lifted. Never starts or repeats a swipe.
        public var isMomentum: Bool
        public var timestamp: TimeInterval
        /// Pointer is over a text field or editor, which scrolls itself.
        public var overEditableText: Bool
        /// Pointer is over content (such as a result log) that can scroll sideways.
        public var overHorizontallyScrollableContent: Bool

        public init(
            fingerDeltaX: Double, deltaY: Double = 0, phase: Phase, isMomentum: Bool = false,
            timestamp: TimeInterval = 0, overEditableText: Bool = false,
            overHorizontallyScrollableContent: Bool = false
        ) {
            self.fingerDeltaX = fingerDeltaX; self.deltaY = deltaY; self.phase = phase
            self.isMomentum = isMomentum; self.timestamp = timestamp
            self.overEditableText = overEditableText
            self.overHorizontallyScrollableContent = overHorizontallyScrollableContent
        }
    }

    public var distanceThreshold: Double = 80
    /// Horizontal travel must exceed vertical travel by this factor.
    public var dominance: Double = 2
    /// A phaseless wheel (no begin/end) counts as a new gesture after this pause.
    public var idleReset: TimeInterval = 0.35

    private var accumulatedX = 0.0
    private var accumulatedY = 0.0
    private var fired = false
    /// The gesture began over a self-scrolling area and stays that area's.
    private var yielded = false
    private var lastTimestamp: TimeInterval = -.infinity

    public init() {}

    /// Returns a direction when the event completes a recognised swipe.
    /// `consumed` tells the caller whether to swallow the event.
    public mutating func handle(_ event: Event) -> (direction: PageDirection?, consumed: Bool) {
        if event.isMomentum { return (nil, fired) }
        if event.phase == .began || event.phase == .none && event.timestamp - lastTimestamp > idleReset {
            reset()
        }
        lastTimestamp = event.timestamp
        defer { if event.phase == .ended || event.phase == .cancelled { reset() } }

        // A gesture that begins over a self-scrolling area belongs to that area
        // for its whole length, even if the pointer drifts off it.
        if accumulatedX == 0, accumulatedY == 0, !fired, !yielded,
           event.overEditableText || event.overHorizontallyScrollableContent {
            yielded = true
        }
        if yielded { return (nil, false) }
        if fired { return (nil, true) }
        accumulatedX += event.fingerDeltaX
        accumulatedY += event.deltaY
        guard abs(accumulatedX) >= distanceThreshold,
              abs(accumulatedX) >= dominance * abs(accumulatedY) else { return (nil, false) }
        fired = true
        return (accumulatedX < 0 ? .forward : .backward, true)
    }

    private mutating func reset() { accumulatedX = 0; accumulatedY = 0; fired = false; yielded = false }
}
