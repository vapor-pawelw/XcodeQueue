import Foundation
import Testing
@testable import XQCore

@Suite struct BuilderPoolPresentationTests {
    private func verifiedPool() -> QueueStatus {
        let slots = (1...2).map {
            BuilderSlotStatus(id: "slot-\($0)", path: "/builders/\($0)", outputDir: "/outputs/\($0)",
                              health: .healthy, checkoutVerified: true)
        }
        let builder = BuilderStatus(mode: .pool, path: slots[0].path, health: .healthy)
        return QueueStatus(schemaVersion: 2, paused: true, builder: builder, readyToEdit: true, builders: slots, jobs: [])
    }

    private func presentation(_ queue: QueueStatus) -> BuilderPoolPresentation {
        BuilderPoolPresentation(builder: queue.builder, slots: queue.builders ?? [], safety: EditSafety(queue),
                                paused: queue.paused, dispatchHeld: queue.dispatchHeld == true)
    }

    @Test func showsBothJobReferencesEvenDuringARecoveryHold() throws {
        var queue = verifiedPool()
        queue.paused = false
        queue.readyToEdit = false
        queue.builders?[0].activeJobId = "job-1"
        queue.builders?[1].activeJobId = "job-2"
        queue.builders?[0].checkoutVerified = false
        queue.builders?[1].checkoutVerified = false
        #expect(queue.builders?.map(\.shortState) == ["job-1", "job-2"])
        #expect(presentation(queue).state == nil, "no duplicate activity headline")
        queue.dispatchHeld = true
        queue.builders?[1].health = .blocked
        #expect(queue.builders?[1].shortState == "job-2 · Blocked")
        let summary = presentation(queue)
        #expect(summary.state == "Dispatch held")
        for text in ["job-1", "job-2", "/builders/1", "/builders/2", "/outputs/1", "/outputs/2", "until recovery"] {
            #expect(summary.details.contains(text))
        }
        #expect(!EditSafety(queue).isSafeToEdit)
    }

    @Test func onlyAPausedIdleVerifiedPoolCanBeSafeToEdit() throws {
        let pool = verifiedPool()
        #expect(presentation(pool).state == "Paused · Safe to edit")
        #expect(pool.builders?.map(\.shortState) == ["Idle", "Idle"])
        for change: (inout QueueStatus) -> Void in [
            { $0.paused = false }, { $0.readyToEdit = false }, { $0.dispatchHeld = true },
            { $0.activeJobIds = ["job-7"] }, { $0.builders?[0].activeJobId = "job-8" },
            { $0.builders?[1].checkoutVerified = false }, { $0.builders?[1].health = .unknown("new") },
            { $0.builders?[0].health = .blocked }, { $0.builder.health = .degraded }, { $0.builders = nil },
            { $0.builders?[1].id = "slot-1" }, { $0.builders?[1].path = "/builders/1" },
            { $0.builders?[0].path = "/replacement" }, { $0.builder.path = "/unexpected" },
            { $0.builders?.reverse() }, { $0.schemaVersion = 1 },
        ] {
            var changed = pool
            change(&changed)
            #expect(!EditSafety(changed).isSafeToEdit)
            #expect(presentation(changed).state?.contains("Safe to edit") != true)
        }
        var pending = pool
        pending.builders?[1].checkoutVerified = false
        #expect(pending.builders?[1].shortState == "Unverified")
    }

    @Test(arguments: ["/builders/1/", "/builders/1/.", "/builders//1", "/builders/x/../1", "relative", "/"])
    func malformedSlotsPreventAdoptionAndEditClearance(_ path: String) {
        var queue = verifiedPool()
        queue.builders?[1].path = path
        #expect(!queue.hasConsistentPoolRegistration)
        #expect(!EditSafety(queue).isSafeToEdit)
    }

    @Test func aTerminalOutcomeCannotHideAnUnfinishedRestoration() throws {
        let cli = try FakeCLI(); defer { cli.cleanUp() }
        var queue = verifiedPool()
        queue.jobs = try XQDecoding.decoder().decode(QueueStatus.self, from: cli.fixture("idle")).jobs
        queue.jobs[0].phase = .restoring
        #expect(queue.jobs[0].isTerminal)
        #expect(EditSafety(queue) == .restoring(jobID: queue.jobs[0].id))
        #expect(presentation(queue).state?.contains("Safe to edit") != true)
    }

    @Test func longDiagnosticHasOneShortReasonAndCompleteCopyableDetails() throws {
        var queue = verifiedPool()
        let message = "Checkout busy in \"/builders/2\": tracked changes\n" + String(repeating: "file ", count: 160)
        let failure = Diagnostic(code: "slot_unverified", message: message, hint: "Inspect this slot and run xq recover.")
        queue.builder.health = .degraded
        queue.builder.blockReason = failure
        queue.builders?[1].health = .blocked
        queue.builders?[1].blockReason = failure
        let summary = presentation(queue)
        #expect(summary.state == "Paused · Degraded")
        #expect(summary.reasons.count == 1)
        let short = try #require(summary.reasons.first)
        #expect(short.hasPrefix("slot-2 · tracked changes") && short.count <= 101 && !short.contains("\n"))
        #expect(summary.details.components(separatedBy: failure.detailText).count == 2, "one complete diagnostic")
        #expect(summary.details.contains("xq recover") && summary.details.contains("/builders/2"))
        #expect(!EditSafety(queue).isSafeToEdit)
    }
}
