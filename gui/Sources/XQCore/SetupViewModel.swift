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
}

/// State and actions behind the setup pages. Each CLI action is a method the UI
/// ties to its own explicitly labelled button. Navigation methods only change
/// `page`.
@MainActor
@Observable
public final class SetupViewModel {
    public var cliPath: String
    public var repositoryPath: String { didSet { if repositoryPath != oldValue { repositoryChanged() } } }

    public private(set) var page: SetupPage = .locations
    public private(set) var detected: [DetectedClient] = []
    public var selectedClients: Set<AgentClient> = []
    public private(set) var scope: WorktreeScope?
    public private(set) var registration: QueueRegistration = .unknown
    public private(set) var activity: SetupActivity?
    public private(set) var queueSetupMessage: String?
    public private(set) var queueSetupError: String?
    public private(set) var outcomes: [AgentClient: InstallOutcome] = [:]
    /// Order the clients were last installed in, for stable display.
    public var finishedOutcomes: [InstallOutcome] { AgentClient.allCases.compactMap { outcomes[$0] } }

    public var swipe = SwipeRecognizer()

    private let locator: ExecutableLocator
    private let runnerFactory: @Sendable () -> any CommandRunning

    public init(
        settings: GUISettings,
        locator: ExecutableLocator = ExecutableLocator(),
        runner: @escaping @Sendable () -> any CommandRunning = { ProcessCommandRunner() }
    ) {
        self.locator = locator
        self.runnerFactory = runner
        self.cliPath = settings.cliPath.isEmpty ? (locator.findXQ()?.path ?? "") : settings.cliPath
        self.repositoryPath = settings.repositoryPath
        scope = WorktreeScope.resolve(repositoryPath)
        redetectClients()
    }

    public var settings: GUISettings { GUISettings(cliPath: cliPath, repositoryPath: repositoryPath) }
    public var isBusy: Bool { activity != nil }
    public var canRunCLI: Bool { settings.isComplete }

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
    }

    // MARK: Queue registration

    private func client() throws -> XQClient { try settings.makeClient(runner: runnerFactory()) }

    /// Read-only: `xq status --json`.
    public func checkQueue() async {
        guard canRunCLI else { registration = .unknown; return }
        activity = .checkingQueue
        registration = .checking
        defer { activity = nil }
        do {
            registration = .registered(try await client().queueStatus().builder.mode)
        } catch XQError.commandFailed(_, _, let stderr) where stderr.contains("xq init") {
            registration = .unregistered
        } catch {
            registration = .unavailable((error as? XQError)?.errorDescription ?? error.localizedDescription)
        }
    }

    /// Runs `xq init` (dedicated builder) or `xq init --use-main-worktree`.
    /// Only ever called from the explicit queue-setup buttons.
    public func setUpQueue(useMainWorktree: Bool = false) async {
        guard canRunCLI, !isBusy else { return }
        activity = .settingUpQueue
        queueSetupMessage = nil; queueSetupError = nil
        do {
            let result = try await client().initialize(useMainWorktree: useMainWorktree)
            queueSetupMessage = result.stdoutString.trimmingCharacters(in: .whitespacesAndNewlines)
        } catch {
            queueSetupError = (error as? XQError)?.errorDescription ?? error.localizedDescription
        }
        activity = nil
        await checkQueue()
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
}
