import Foundation
import Observation

/// Remembers only that onboarding was shown and closed. It is a GUI preference
/// and never touches agent configuration or the queue.
public struct OnboardingPreference: Sendable {
    private static let dismissedKey = "xq.onboarding.dismissed"

    /// First run is offered only when nothing configured the app: no launch
    /// argument or environment injection (fixtures, tests), no saved complete
    /// settings, no earlier dismissal and no job already known to be active.
    public static func shouldPresentFirstRun(
        settings: GUISettings,
        arguments: [String] = CommandLine.arguments,
        environment: [String: String] = ProcessInfo.processInfo.environment,
        defaults: UserDefaults = .standard,
        hasActiveJob: Bool = false
    ) -> Bool {
        if hasActiveJob || GUISettings.isInjected(arguments: arguments, environment: environment) { return false }
        if settings.isComplete || defaults.bool(forKey: dismissedKey) { return false }
        return true
    }

    public static func markDismissed(defaults: UserDefaults = .standard) {
        defaults.set(true, forKey: dismissedKey)
    }
}

extension GUISettings {
    /// A launch that names the CLI or repository explicitly is already
    /// configured, however partially, and must not be interrupted.
    public static func isInjected(arguments: [String], environment: [String: String]) -> Bool {
        arguments.contains("--xq-path") || arguments.contains("--repo")
            || environment[cliEnvironmentKey] != nil || environment[repositoryEnvironmentKey] != nil
    }
}

public enum QueueRegistration: Equatable, Sendable {
    case unknown
    case checking
    case registered(BuilderMode)
    /// `xq` reports the repository has no builder yet.
    case unregistered
    case unavailable(String)
}

public enum SetupActivity: Equatable, Sendable {
    case checkingQueue
    case settingUpQueue
    case installing(AgentClient)
    case settingUpTerminal
}

/// One thing the confirmation will do.
public struct PlannedAction: Identifiable, Equatable, Sendable {
    public enum Kind: Equatable, Sendable { case queue, agent(AgentClient), terminal }
    public var kind: Kind
    public var title: String
    public var details: [String]
    public var id: String {
        switch kind {
        case .queue: "queue"
        case .agent(let client): "agent-\(client.rawValue)"
        case .terminal: "terminal"
        }
    }
}

/// State and actions behind the setup pages. Navigation only changes `page`.
/// Nothing is registered, installed or written until `confirm()`, which the UI
/// ties to the single explicit confirmation button.
@MainActor
@Observable
public final class SetupViewModel {
    /// The executable the GUI runs. The default is the app's bundled xq.
    public private(set) var cliPath: String
    public private(set) var cliSource: CLISource
    public private(set) var cliNotice: String?
    private var previousCLIPath: String?
    public var repositoryPath: String { didSet { if repositoryPath != oldValue { repositoryChanged() } } }

    public private(set) var page: SetupPage = .choose
    public private(set) var detected: [DetectedClient] = []
    public var selectedClients: Set<AgentClient> = []
    /// Advanced: register the main worktree itself instead of a dedicated builder.
    public var useMainWorktree = false
    /// Offer the Terminal command. On by default when there is something to install.
    public var installTerminalCommand = true
    public private(set) var scope: WorktreeScope?
    public private(set) var registration: QueueRegistration = .unknown
    public private(set) var terminalStatus: TerminalCommandStatus
    public private(set) var activity: SetupActivity?
    public private(set) var queueSetupMessage: String?
    public private(set) var queueSetupError: String?
    public private(set) var outcomes: [AgentClient: InstallOutcome] = [:]
    public private(set) var terminalOutcome: TerminalCommandOutcome?
    /// True once a confirmation has run in this session.
    public private(set) var hasRun = false
    /// Order the clients were last installed in, for stable display.
    public var finishedOutcomes: [InstallOutcome] { AgentClient.allCases.compactMap { outcomes[$0] } }

    public var swipe = SwipeRecognizer()
    /// Called after a confirmed setup, so the window can adopt the new settings
    /// and refresh the queue without waiting for the sheet to close.
    public var onApplied: (@MainActor (GUISettings) -> Void)?

    private let locator: ExecutableLocator
    private let runnerFactory: @Sendable () -> any CommandRunning
    private let terminal: TerminalCommandInstaller
    private let bundled: URL?

    public init(
        settings: GUISettings,
        locator: ExecutableLocator = ExecutableLocator(),
        runner: @escaping @Sendable () -> any CommandRunning = { ProcessCommandRunner() },
        terminal: TerminalCommandInstaller? = nil,
        bundled: URL? = BundledCLI.locate()
    ) {
        self.locator = locator
        self.runnerFactory = runner
        self.bundled = bundled
        let installer = terminal ?? TerminalCommandInstaller(
            home: URL(fileURLWithPath: locator.home, isDirectory: true), source: bundled,
            environment: locator.environment, runner: runner())
        self.terminal = installer
        var settings = settings
        if settings.cliPath.isEmpty { settings.useDefaultCLI(bundled: bundled) }
        cliPath = settings.cliPath; cliSource = settings.cliSource; cliNotice = settings.cliNotice
        previousCLIPath = settings.previousCLIPath
        repositoryPath = settings.repositoryPath
        terminalStatus = installer.inspect()
        installTerminalCommand = !terminalStatus.isCurrent && terminalStatus.canRepair
        scope = WorktreeScope.resolve(repositoryPath)
        redetectClients()
    }

    public var settings: GUISettings {
        GUISettings(
            cliPath: cliPath, repositoryPath: repositoryPath, cliSource: cliSource, cliNotice: cliNotice,
            previousCLIPath: previousCLIPath)
    }
    public var isBusy: Bool { activity != nil || isConfirming }
    /// A confirmed setup is in progress, including the gaps between its steps.
    public private(set) var isConfirming = false
    public var canRunCLI: Bool { settings.isComplete }

    // MARK: Advanced executable

    /// Chooses an executable explicitly. An empty path goes back to the default.
    public func useCustomCLI(_ path: String) {
        var updated = settings
        updated.useCustomCLI(path, bundled: bundled)
        apply(updated)
    }

    public func useBundledCLI() {
        var updated = settings
        updated.useDefaultCLI(bundled: bundled)
        apply(updated)
    }

    private func apply(_ updated: GUISettings) {
        cliPath = updated.cliPath; cliSource = updated.cliSource; cliNotice = updated.cliNotice
        previousCLIPath = updated.previousCLIPath
        registration = .unknown
    }

    // MARK: Navigation (never runs the CLI)

    public var canGoBack: Bool { page.rawValue > 0 }
    public var canGoForward: Bool { page.rawValue < SetupPage.allCases.count - 1 }
    public var isLastPage: Bool { !canGoForward }

    public func goBack() { if let p = SetupPage(rawValue: page.rawValue - 1) { page = p } }
    public func goForward() { if let p = SetupPage(rawValue: page.rawValue + 1) { page = p } }
    public func go(to page: SetupPage) { self.page = page }

    /// Returns whether the event was consumed as page navigation.
    @discardableResult
    public func handleScroll(_ event: SwipeRecognizer.Event) -> Bool {
        let result = swipe.handle(event)
        switch result.direction {
        case .forward?: goForward()
        case .backward?: goBack()
        case nil: break
        }
        return result.consumed
    }

    // MARK: Detection (file presence only)

    public func redetectClients() {
        detected = locator.detectClients()
        selectedClients = Set(detected.map(\.client))
    }

    public func detection(for client: AgentClient) -> DetectedClient? { detected.first { $0.client == client } }

    private func repositoryChanged() {
        scope = WorktreeScope.resolve(repositoryPath)
        registration = .unknown
        queueSetupMessage = nil; queueSetupError = nil
        outcomes = [:]
        terminalOutcome = nil
        hasRun = false
    }

    /// Read-only: refreshes what the Terminal command looks like on disk.
    public func refreshTerminalStatus() { terminalStatus = terminal.inspect() }

    // MARK: Plan

    private var terminalPlan: TerminalCommandPlan { terminal.plan(for: terminalStatus) }

    /// What confirming will do, in the order it runs. Work that is already done
    /// is left out.
    public var plannedActions: [PlannedAction] {
        var actions: [PlannedAction] = []
        let root = scope?.root ?? repositoryPath
        if case .unregistered = registration {
            actions.append(PlannedAction(
                kind: .queue,
                title: useMainWorktree ? "Register this checkout as the builder" : "Create a dedicated builder",
                details: [useMainWorktree
                    ? "Jobs switch the branch of \(root). Edit it only when the queue says it is safe."
                    : "A linked builder worktree under ~/.local/share/xcodequeue keeps your checkout free."]))
        }
        for client in AgentClient.allCases where selectedClients.contains(client) && outcomes[client]?.isSuccess != true {
            actions.append(PlannedAction(
                kind: .agent(client), title: "Add the XcodeQueue skill and hooks for \(client.displayName)",
                details: ["Project files inside \(root) only. Global agent settings are not touched."]))
        }
        if installTerminalCommand {
            let plan = terminalPlan
            if !plan.isEmpty {
                actions.append(PlannedAction(kind: .terminal, title: "Use xq in Terminal", details: plan.actions))
            }
        }
        return actions
    }

    /// Reasons something chosen will not happen (for example an existing file).
    public var plannedNotes: [String] { installTerminalCommand ? terminalPlan.notes : [] }

    public var canConfirm: Bool {
        canRunCLI && scope != nil && !isBusy && registrationIsKnown && !plannedActions.isEmpty
    }

    /// The queue was read, so the plan knows whether a builder is still needed.
    private var registrationIsKnown: Bool {
        switch registration {
        case .registered, .unregistered: true
        case .unknown, .checking, .unavailable: false
        }
    }

    // MARK: Queue registration

    private func client() throws -> XQClient { try settings.makeClient(runner: runnerFactory()) }

    /// Read-only: `xq status --json`.
    public func checkQueue() async {
        guard canRunCLI else { registration = .unknown; return }
        let before = activity
        let repository = repositoryPath
        activity = .checkingQueue
        registration = .checking
        defer { activity = before }
        let result: QueueRegistration
        do {
            result = .registered(try await client().queueStatus().builder.mode)
        } catch XQError.commandFailed(_, _, let stderr) where stderr.contains("xq init") {
            result = .unregistered
        } catch {
            result = .unavailable((error as? XQError)?.errorDescription ?? error.localizedDescription)
        }
        // The folder changed while xq was answering: that answer is for another repository.
        if repository == repositoryPath { registration = result }
    }

    /// Runs `xq init` (dedicated builder) or `xq init --use-main-worktree`.
    public func setUpQueue(useMainWorktree: Bool = false) async {
        guard canRunCLI, !isBusy else { return }
        await runQueueSetup(useMainWorktree: useMainWorktree)
        await checkQueue()
    }

    private func runQueueSetup(useMainWorktree: Bool) async {
        activity = .settingUpQueue
        queueSetupMessage = nil; queueSetupError = nil
        defer { activity = nil }
        do {
            let result = try await client().initialize(useMainWorktree: useMainWorktree)
            queueSetupMessage = result.stdoutString.trimmingCharacters(in: .whitespacesAndNewlines)
        } catch {
            queueSetupError = (error as? XQError)?.errorDescription ?? error.localizedDescription
        }
    }

    // MARK: Agent installation

    /// `xq install <client>` for each selected client in a fixed order. One
    /// client's conflict or failure never stops the next.
    public func installSelected() async {
        guard canRunCLI, !isBusy else { return }
        for client in AgentClient.allCases where selectedClients.contains(client) {
            await runInstall(client)
        }
    }

    public func install(_ client: AgentClient) async {
        guard canRunCLI, !isBusy else { return }
        await runInstall(client)
    }

    private func runInstall(_ target: AgentClient) async {
        activity = .installing(target)
        defer { activity = nil }
        do {
            outcomes[target] = try await client().install(target)
        } catch {
            outcomes[target] = .notRun(target, message: (error as? XQError)?.errorDescription ?? error.localizedDescription)
        }
    }

    // MARK: Confirmed setup

    /// Runs everything in `plannedActions`: the queue, each chosen client, then the
    /// Terminal command. Each step is independent, so one failure never hides
    /// another's result. Afterwards the queue, Terminal command and results are
    /// read again. Only the confirmation button calls this.
    public func confirm() async {
        guard canConfirm else { return }
        isConfirming = true
        defer { isConfirming = false }
        let planned = plannedActions
        let runsQueue = planned.contains { $0.kind == .queue }
        let clients = AgentClient.allCases.filter { client in planned.contains { $0.kind == .agent(client) } }
        let runsTerminal = planned.contains { $0.kind == .terminal }

        if runsQueue { await runQueueSetup(useMainWorktree: useMainWorktree) }
        for client in clients { await runInstall(client) }
        if runsTerminal {
            activity = .settingUpTerminal
            terminalOutcome = await terminal.apply()
            activity = nil
        }
        hasRun = true
        refreshTerminalStatus()
        await checkQueue()
        onApplied?(settings)
    }
}
