import Foundation
import Testing
@testable import XQCore

@Suite struct JobSearchTests {
    private let active: Job
    private let queued: Job

    init() throws {
        let url = try #require(Bundle.module.url(forResource: "active", withExtension: "json", subdirectory: "Fixtures"))
        let status = try XQDecoding.decoder().decode(QueueStatus.self, from: Data(contentsOf: url))
        active = try #require(status.activeJob)
        queued = try #require(status.jobs.first(where: { $0.phase == .queued }))
    }

    private func finished(_ sequence: UInt64, _ outcome: JobOutcome) -> Job {
        var job = active
        job.id = "job-\(sequence)"
        job.sequence = sequence
        job.phase = nil
        job.outcome = outcome
        return job
    }

    @Test func matchesTitleCompleteArgumentsBranchAndCommitAcrossTerms() {
        var build = finished(10, .succeeded)
        build.argv = ["xcrun", "xcodebuild", "-scheme", "Café App", "-derivedDataPath", "out/TestCache"]
        build.branch = "feature/Design"
        for text in ["  \t\n ", "build Café App", "XCRUN", "-deriveddataPath out/testcache",
                     "DESIGN cafe", build.shortCommit, build.commit.uppercased(), "job-10"] {
            let results = JobSearch(text: text).results(active: [], queued: [], history: [build])
            #expect(results.history == [build], "Missing match for \(text)")
        }
        #expect(!JobSearch(text: " \n  ").results(active: [], queued: [], history: [build]).isFiltering)
        #expect(JobSearch(text: "Design nonesuch").results(active: [], queued: [], history: [build]).history.isEmpty)
        let detached = JobSearch(text: "Detached HEAD").results(active: [], queued: [queued], history: [])
        #expect(detached.queued == [queued])
    }

    @Test func searchIndexesAliasesTitlesAndPurposeAlongsideTheRealBranch() async {
        var labeled = finished(101, .succeeded)
        labeled.branch = "feature/APP-824-offline-tickets-search"
        labeled.branchAlias = "Bilety bez połączenia"
        labeled.submittedTitle = "Wyszukaj bilet na pociąg regionalny"
        labeled.purpose = "Sprawdź widok po ponownym uruchomieniu."
        let index = await JobSearch.Index().updating(with: [labeled])
        for text in ["bilety połączenia", "WYSZUKAJ", "APP-824", "bilet sprawdź offline", "regionalny"] {
            #expect(JobSearch(text: text).results(active: [], queued: [], history: [labeled], index: index).firstMatchID == labeled.id)
        }
        labeled.branchAlias = "Stored tickets"
        let updated = await index.updating(with: [labeled])
        #expect(JobSearch(text: "Stored").results(active: [], queued: [], history: [labeled], index: updated).firstMatchID == labeled.id)
        #expect(JobSearch(text: "Bilety").results(active: [], queued: [], history: [labeled], index: updated).firstMatchID == nil)
    }

    @Test func groupingUsesTheRealBranchAndLeavesBothTimelineAndDispatchOrderAlone() {
        var a = finished(9, .succeeded)
        a.branch = "main"
        var b = finished(8, .failed)
        b.branch = "fix/route"
        b.branchAlias = "Offline route search"
        var c = finished(7, .succeeded)
        c.branch = "main"
        var d = finished(6, .cancelled)
        d.branch = ""
        var e = finished(5, .failed)
        e.branch = b.branch
        e.branchAlias = "Older alias"
        var waiting = queued
        waiting.id = "job-11"
        waiting.branch = "fix/route"
        let timeline = [a, b, c, d, e]
        let result = JobSearch().results(active: [active], queued: [queued, waiting], history: timeline)
        let groups = result.historyByBranch
        #expect(groups.map(\.label) == ["main", "fix/route", "Detached HEAD"])
        #expect(groups.map(\.jobs) == [[a, c], [b, e], [d]])
        #expect(result.history == timeline && result.queued == [queued, waiting] && result.active == [active])
        #expect(result.visibleSelection(e.id) == e.id)

        let exact = JobSearch(branch: "fix/route").results(active: [active], queued: [queued, waiting], history: timeline)
        #expect(exact.history == [b, e] && exact.active == [active] && exact.queued == [waiting])
        #expect(exact.firstMatchID == waiting.id && exact.visibleSelection(a.id) == nil)
        let detached = JobSearch(branch: "").results(active: [], queued: [], history: timeline)
        #expect(detached.history == [d])
        let unsuccessful = JobSearch(unsuccessfulOnly: true, branch: "main")
        #expect(unsuccessful.results(active: [], queued: [], history: timeline).history.isEmpty)
    }

    @Test func identicalAliasesStillShowDistinctGitNames() {
        var a = finished(4, .succeeded)
        a.branch = "fix/map"
        a.branchAlias = "Map search results"
        var b = finished(3, .failed)
        b.branch = "fix/map-2"
        b.branchAlias = a.branchAlias
        var previous = finished(2, .succeeded)
        previous.branch = b.branch
        let timeline = [a, b, previous]
        let results = JobSearch().results(active: [], queued: [], history: timeline)
        #expect(results.historyByBranch.map(\.label) == [a.branch, b.branch])
        #expect(JobSearch(branch: a.branch).results(active: [], queued: [], history: timeline).history == [a])
        let recentlyUsed = JobSearch.recentBranches(in: timeline.reversed())
        #expect(recentlyUsed.map(\.label) == [a.branch, b.branch])
        #expect(JobSearch.recentBranches(in: timeline.reversed(), limit: 1).map(\.id) == [a.branch])
    }

    @Test func theBranchMenuAndGroupAlwaysShowGitNames() {
        var first = finished(1, .succeeded)
        first.branch = "feature/route-planning"
        first.branchAlias = "First name"
        var second = finished(2, .succeeded)
        second.branch = first.branch
        second.branchAlias = "Saved route planning"
        var recent = finished(3, .succeeded)
        recent.branch = first.branch
        let rows = [first, second, recent]
        #expect(JobSearch.recentBranches(in: rows).first?.label == recent.branch)
        #expect(JobSearch().results(active: [], queued: [], history: rows.reversed())
            .historyByBranch.first?.label == recent.branch)
        var main = finished(4, .succeeded)
        main.branch = "main"
        second.branchAlias = "main"
        #expect(JobSearch.recentBranches(in: [first, second, main]).map(\.label) == ["main", first.branch])
        #expect(JobSearch.recentBranches(in: rows, limit: 0).isEmpty)
    }

    @Test func fullReferencesAreExactAndLegacyNumbersNeverBecomeIDs() {
        let first = finished(1, .failed)
        var legacy = finished(7, .failed)
        legacy.id = "job-LEGACYZx20"
        let history = [finished(100, .failed), finished(10, .failed), legacy, first]
        for (text, id) in [("JOB-1", first.id), ("job-1 Team", first.id), ("legacyZX", legacy.id), ("#7", legacy.id)] {
            let results = JobSearch(text: text).results(active: [], queued: [], history: history)
            #expect(results.history.map(\.reference) == [id])
            #expect(results.firstMatchID == id)
        }
        #expect(JobSearch(text: "job-7").results(active: [], queued: [], history: history).history.isEmpty)
    }

    @Test func unsuccessfulMeansKnownFailuresTimeoutsAndCancellationsInHistoryOrder() {
        let history = [finished(7, .cancelled), finished(6, .succeeded), finished(5, .failed),
                       finished(4, .unknown("future")), finished(3, .timedOut)]
        let filter = JobSearch(unsuccessfulOnly: true)
        let results = filter.results(active: [active], queued: [queued], history: history)
        #expect(results.active == [active])
        #expect(results.queued.isEmpty)
        #expect(results.history.map(\.reference) == ["job-7", "job-5", "job-3"])
        #expect(results.firstMatchID == "job-7")
        #expect(results.visibleSelection("job-6") == nil)
        #expect(results.visibleSelection("job-5") == "job-5")
        #expect(results.visibleSelection(active.id) == active.id)
        let combined = JobSearch(text: "job-6", unsuccessfulOnly: true)
        #expect(combined.results(active: [active], queued: [queued], history: history).firstMatchID == nil)
    }

    @Test func pinnedBuildersNeverMaskAnEmptySearchOrInterceptReturn() {
        var second = queued
        second.phase = .restoring
        let activeJobs = [active, second]
        let history = [finished(4, .failed)]
        for (text, match) in [("job-2", second.id), ("job-4", "job-4"), ("unrelated", nil)] {
            let results = JobSearch(text: text).results(active: activeJobs, queued: [], history: history)
            #expect(results.active == activeJobs)
            #expect(results.firstMatchID == match)
        }
        let waiting = JobSearch(text: "bazel").results(active: [active], queued: [queued], history: history)
        #expect(waiting.firstMatchID == queued.id)
        #expect(waiting.queued == [queued])
        #expect(waiting.history.isEmpty)
    }

    @Test func preparedIndexTracksCurrentJobsAndNeverReturnsStaleMetadataOrOutcomes() async {
        let history = [finished(4, .succeeded), finished(3, .failed)]
        let index = await JobSearch.Index().updating(with: history + [active, queued])
        for text in ["TEAM", "feature/queue", "01234567", "job-4", "missing", "-schema", "//app:tests"] {
            let search = JobSearch(text: text)
            let direct = search.results(active: [active], queued: [queued], history: history)
            let indexed = search.results(active: [active], queued: [queued], history: history, index: index)
            #expect(indexed.firstMatchID == direct.firstMatchID)
            #expect(indexed.queued == direct.queued)
            #expect(indexed.history == direct.history)
        }
        var changed = history[0]
        changed.argv = ["make", "check"]
        changed.outcome = .failed
        let updated = history + [finished(1, .timedOut)]
        let filter = JobSearch(text: "Team", unsuccessfulOnly: true)
        #expect(filter.results(active: [], queued: [], history: updated, index: index).history.map(\.id)
                == ["job-3", "job-1"])
        let replacement = JobSearch(text: "check", unsuccessfulOnly: true)
        #expect(replacement.results(active: [], queued: [], history: [changed], index: index).firstMatchID == "job-4")
    }

    @MainActor
    @Test func filteringDoesNotSwitchTheOpenDetailOrChangeLogsAcrossRefreshes() async throws {
        let cli = try FakeCLI()
        defer { cli.cleanUp() }
        try cli.setStatus("blocked")
        try cli.write("warning: retained\n", as: "logs.txt")
        let model = cli.viewModel()
        model.selectedJobID = "job-1"
        let filter = JobSearch(text: "unrelated")
        for search in [filter, filter, JobSearch()] {
            await model.refresh()
            let results = search.results(active: model.runningJobs, queued: model.queuedJobs, history: model.historyJobs)
            #expect(results.visibleSelection(model.selectedJobID) == (results.isFiltering ? nil : "job-1"))
            #expect(model.selectedJob?.id == "job-1")
            #expect(model.selectedJobOutput == .captured("warning: retained\n", refreshIssue: nil))
            #expect(model.status?.builder.health == .blocked)
        }
        #expect(cli.calls().allSatisfy { $0 == ["status", "--json"] || $0 == ["logs", "job-1", "--tail", "200"] })
    }
}
