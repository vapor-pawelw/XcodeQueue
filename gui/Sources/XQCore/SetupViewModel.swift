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

/// Keep only what setup needs from a successful read. Discarding the job list
/// also avoids recomputing edit safety each time the plan is drawn.
private struct RegisteredBuilder {
    let mode: BuilderMode
    let path: String
    let paused: Bool
    let safety: EditSafety

    init(_ status: QueueStatus) {
        mode = status.builder.mode
        path = status.builder.path
        paused = status.paused
        safety = EditSafety(status)
    }

    var upgradeRefusal: String? {
        switch safety {
        case .safeToEdit: return nil
        case .blocked, .poolDegraded:
            return "Can’t add a second builder while the first is blocked or unavailable. Check xq doctor, resolve any issues and click Refresh."
        default:
            if !paused {
                return "To add a second builder, open this queue and pause it, or run xq pause in this repository. Wait for active jobs and the worker to finish, then refresh."
            }
            return "Before adding a second builder, wait for jobs and maintenance to finish and the checkout to be verified. Click Refresh or check xq doctor."
        }
    }
}

extension BuilderChoice {
    public var explanation: String {
        switch self {
        case .dedicated:
            "Jobs run in a separate worktree. Your existing worktrees stay untouched."
        case .pool:
            "Only independent jobs submitted with xq run --isolated can overlap. Other jobs run one at a time. The second worktree uses extra disk space. Builder setup leaves existing worktrees untouched."
        case .mainWorktree:
            "Jobs switch the branch of the main checkout. Edit it only when the queue confirms it’s safe."
        }
    }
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
    public var files: [String] = []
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
    public var repositoryPath: String { didSet { if repositoryPath != oldValue { targetChanged() } } }

    public private(set) var page: SetupPage = .choose
    public private(set) var detected: [DetectedClient] = []
    public var selectedClients: Set<AgentClient> = []
    public var agentScope: AgentInstallScope = .account {
        didSet {
            guard oldValue != agentScope else { return }
            // A successful installation in one scope is never a request to
            // install a second copy in the other scope.
            selectedClients.subtract(outcomes.compactMap { $1.isSuccess ? $0 : nil })
            outcomes = [:]
            migrations = [:]
            if !adjustedClients { selectedClients = suggestedClients }
            selectedClients = selectedClients.filter { !installedForAccount($0) && migration(for: $0) == nil }
        }
    }
    // A detection or an earlier install choice can never opt into removing
    // project files. Each move requires its own selection and reviewed token.
    private var migrations: [AgentClient: String] = [:]
    public var agentSelection: AgentSelection {
        AgentSelection(scope: agentScope, clients: selectedClients.union(migrations.keys), migrations: migrations)
    }
    private var accountFiles: AgentFileReport?
    private var accountCheckFailed = false
    public private(set) var checkingAgents = false
    private var localIntegrations: Set<AgentClient> = []
    @ObservationIgnored private var adjustedClients = false
    @ObservationIgnored private var agentInspection = UUID()
    /// Advanced. A new target always starts with its actual registration or
    /// one dedicated builder. Only an explicit choice can request an upgrade.
    public var builderChoice: BuilderChoice = .dedicated
    /// Offer the Terminal command. On by default when there is something to install.
    public var installTerminalCommand = true
    private var worktree: SetupWorktree?
    public var scope: WorktreeScope? { worktree?.scope }
    public private(set) var registration: QueueRegistration = .unknown
    private var lastBuilder: RegisteredBuilder?
    public var queuePaused: Bool {
        guard case .registered = registration else { return false }
        return lastBuilder?.paused == true
    }
    // Both a target change (including A → B → A) and a newer status read
    // invalidate earlier responses, even when the subprocess ignores cancellation.
    @ObservationIgnored private var operation = UUID()
    public private(set) var reviewNotice: String?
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
        worktree = SetupWorktree(repositoryPath)
        redetectClients()
    }

    public var settings: GUISettings {
        GUISettings(
            cliPath: cliPath, repositoryPath: repositoryPath, cliSource: cliSource, cliNotice: cliNotice,
            previousCLIPath: previousCLIPath)
    }

    /// Keep the user's entry in the field, but never pass a mutable alias to
    /// xq or store it when opening the queue. Review names this exact root.
    private var worktreeSettings: GUISettings {
        var pinned = settings
        pinned.repositoryPath = scope?.root ?? ""
        return pinned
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
        guard updated != settings else { return }
        cliPath = updated.cliPath; cliSource = updated.cliSource; cliNotice = updated.cliNotice
        previousCLIPath = updated.previousCLIPath
        accountFiles = nil
        accountCheckFailed = false
        targetChanged()
    }

    // MARK: Navigation (never runs the CLI)

    public var canGoBack: Bool { page.rawValue > 0 }
    public var canGoForward: Bool { page.rawValue < SetupPage.allCases.count - 1 }
    public var isLastPage: Bool { !canGoForward }

    public func goBack() { if let p = SetupPage(rawValue: page.rawValue - 1) { go(to: p) } }
    public func goForward() { if let p = SetupPage(rawValue: page.rawValue + 1) { go(to: p) } }
    public func go(to page: SetupPage) { if !isConfirming { self.page = page } }

    /// Returns whether the event was consumed as page navigation.
    @discardableResult
    public func handleScroll(_ event: SwipeRecognizer.Event) -> Bool {
        guard !isConfirming else { return false }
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
        adjustedClients = false
        migrations = [:]
        selectedClients = suggestedClients
    }

    public func prepareIntegrationReview() {
        adjustedClients = true
        selectedClients = []
        migrations = [:]
        installTerminalCommand = false
    }

    public func detection(for client: AgentClient) -> DetectedClient? { detected.first { $0.client == client } }

    public func selectClient(_ client: AgentClient, selected: Bool) {
        guard !isConfirming, !selected || (!installedForAccount(client) && migration(for: client) == nil) else { return }
        adjustedClients = true
        if selected { selectedClients.insert(client) } else { selectedClients.remove(client) }
    }

    public func accountFiles(for client: AgentClient) -> AgentFiles? {
        accountFiles?.clients.first { $0.target == client }
    }

    public func installedForAccount(_ client: AgentClient) -> Bool {
        agentScope == .account && accountFiles(for: client)?.state == .installed
    }

    public func migration(for client: AgentClient) -> WorktreeAgentFiles? {
        guard agentScope == .account, let files = accountFiles(for: client),
              files.state != .unavailable, files.state != .conflict,
              let local = files.worktree, local.canMigrate else { return nil }
        return local
    }

    public func isMoving(_ client: AgentClient) -> Bool { migrations[client] != nil }

    public var needsWorktreeInspection: Bool {
        agentScope == .account && !checkingAgents && localIntegrations.contains {
            accountFiles(for: $0)?.worktree == nil
        }
    }

    public func selectMigration(_ client: AgentClient, selected: Bool) {
        guard !isConfirming, !checkingAgents, let token = migration(for: client)?.previewToken else { return }
        adjustedClients = true
        selectedClients.remove(client)
        migrations[client] = selected ? token : nil
    }

    private var suggestedClients: Set<AgentClient> {
        if agentScope == .account && accountCheckFailed { return [] }
        return Set(detected.map(\.client).filter { client in
            guard !localIntegrations.contains(client) else { return false }
            switch accountFiles(for: client)?.state {
            case .installed, .conflict, .unavailable: return false
            case .update: return agentScope == .account
            case .missing, nil: return true
            }
        })
    }

    public func integrationHint(for client: AgentClient) -> String? {
        if migration(for: client) != nil {
            return installedForAccount(client) ? "Remove project copy" : "Move to account"
        }
        if agentScope == .account, accountFiles(for: client)?.worktree?.detail != nil {
            return "Review project files"
        }
        if localIntegrations.contains(client) && accountFiles(for: client)?.state == .installed {
            return "In both locations"
        }
        if localIntegrations.contains(client) { return "In worktree" }
        switch accountFiles(for: client)?.state {
        case .installed: return agentScope == .account ? "Installed" : "Installed for account"
        case .update: return "Update available"
        case .conflict: return "Custom files"
        case .unavailable: return "Check settings"
        case .missing, nil:
            if agentScope == .account && accountCheckFailed { return "Check xq version" }
            return detection(for: client) == nil ? nil : "Detected"
        }
    }

    /// Ask for file status only. The client decides whether its hooks are trusted.
    public func inspectAgents(debounce: Bool = false) async {
        guard !cliPath.isEmpty, !isConfirming, !hasRun || page == .choose else { return }
        let token = UUID()
        agentInspection = token
        checkingAgents = true
        defer { if token == agentInspection { checkingAgents = false } }
        let original = settings
        let currentSelection = selectedClients
        let root = scope?.root
        if debounce { try? await Task.sleep(for: .milliseconds(150)) }
        guard !Task.isCancelled, agentInspection == token else { return }
        let local = await Task.detached { AgentClient.localIntegrations(at: root) }.value
        let canInspect = cliSource == .bundled || root != nil
        var files: AgentFileReport?
        if !Task.isCancelled, canInspect {
            files = await AgentFileReport.inspect(executable: original.cliPath, home: locator.home, root: root,
                                                  local: local, runner: runnerFactory())
        }
        guard !Task.isCancelled, agentInspection == token, settings == original, !isConfirming else { return }
        localIntegrations = local.union(files?.clients.compactMap { $0.worktree == nil ? nil : $0.target } ?? [])
        accountFiles = files
        migrations = migrations.filter { migration(for: $0.key)?.previewToken == $0.value }
        accountCheckFailed = canInspect && files == nil
        if !adjustedClients && selectedClients == currentSelection && !hasRun {
            // A late inspection may remove redundant work on Review, never
            // add an integration that was absent from the Choose page.
            if page == .choose { selectedClients = suggestedClients }
            else { selectedClients.formIntersection(suggestedClients) }
        }
        selectedClients = selectedClients.filter { !installedForAccount($0) && migration(for: $0) == nil }
    }

    private func targetChanged() {
        agentInspection = UUID()
        checkingAgents = false
        localIntegrations = []
        accountFiles?.clearWorktree()
        migrations = [:]
        operation = UUID()
        activity = nil
        isConfirming = false
        worktree = SetupWorktree(repositoryPath)
        registration = .unknown
        lastBuilder = nil
        builderChoice = .dedicated
        reviewNotice = nil
        queueSetupMessage = nil; queueSetupError = nil
        outcomes = [:]
        terminalOutcome = nil
        hasRun = false
    }

    /// The field may be unchanged while a symlink or checkout has been
    /// replaced. Invalidate the plan and all replies from its old target.
    private func targetIsCurrent(_ request: UUID) -> Bool {
        guard request == operation else { return false }
        guard let worktree, worktree == SetupWorktree(repositoryPath) else {
            let previous = scope?.root
            let mayHaveRun = isConfirming || (activity != nil && activity != .checkingQueue)
            targetChanged()
            refreshTerminalStatus()
            var message = "The selected worktree changed or is unavailable. Click Refresh and review the worktree before continuing."
            if mayHaveRun, let previous { message += " Check \(previous) for steps already run." }
            registration = .unavailable(message)
            return false
        }
        return true
    }

    /// Read-only: refreshes what the Terminal command looks like on disk.
    public func refreshTerminalStatus() { terminalStatus = terminal.inspect() }

    // MARK: Plan

    private var terminalPlan: TerminalCommandPlan { terminal.plan(for: terminalStatus) }

    /// Adopting a readable queue only changes the app's selection. In particular
    /// it must be possible to open and pause it without installing anything.
    public var existingQueueSettings: GUISettings? {
        guard !isBusy, canRunCLI, scope != nil, case .registered(let mode) = registration else { return nil }
        if case .unknown = mode { return nil }
        return worktreeSettings
    }

    /// Recheck on the click, not just when SwiftUI rendered the button.
    public func settingsForAdoption() -> GUISettings? {
        guard let existing = existingQueueSettings, targetIsCurrent(operation) else { return nil }
        return existing
    }

    public var builderRefusal: String? {
        guard case .registered(let mode) = registration else { return nil }
        if mode == builderChoice.mode { return nil }
        switch mode {
        case .mainWorktree:
            return "This queue uses the main worktree. Only a dedicated builder can be upgraded to a pool."
        case .pool:
            return "This queue already has two dedicated builders. Keep the existing pool."
        case .unknown:
            return "This app doesn’t support the registered builder mode. Update XcodeQueue or choose a compatible xq in Advanced."
        case .dedicated:
            guard builderChoice == .pool else {
                return "This queue already has a dedicated builder. Keep it or add a second dedicated builder."
            }
            guard let lastBuilder else { return "Refresh the queue before adding a builder." }
            return lastBuilder.upgradeRefusal
        }
    }

    private var builderInitialization: BuilderInitialization? {
        guard builderRefusal == nil else { return nil }
        switch registration {
        case .unregistered: return .create(builderChoice)
        case .registered(.dedicated) where builderChoice == .pool: return .upgradeToPool
        default: return nil
        }
    }

    private var builderAction: PlannedAction? {
        guard let initialization = builderInitialization else { return nil }
        let command = "xq " + XQSetupCommand.initialize(initialization).arguments.joined(separator: " ")
        switch initialization {
        case .create(.dedicated):
            return PlannedAction(kind: .queue, title: "Create a dedicated builder",
                                 details: ["\(command) creates one linked worktree under ~/.local/share/xcodequeue and leaves your checkout free."])
        case .create(.mainWorktree):
            return PlannedAction(kind: .queue, title: "Register the repository’s main worktree as the builder",
                                 details: [command, BuilderChoice.mainWorktree.explanation])
        case .create(.pool):
            return PlannedAction(kind: .queue, title: "Create two dedicated builders",
                                 details: ["\(command) creates two persistent worktrees under ~/.local/share/xcodequeue.",
                                           BuilderChoice.pool.explanation])
        case .upgradeToPool:
            return PlannedAction(kind: .queue, title: "Add a second dedicated builder",
                                 details: ["\(command) keeps the first builder, history and queued jobs. The queue stays paused until you resume it.",
                                           BuilderChoice.pool.explanation])
        }
    }

    /// What confirming will do, in the order it runs. Work that is already done
    /// is left out.
    public var plannedActions: [PlannedAction] {
        var actions: [PlannedAction] = []
        let root = scope?.root ?? repositoryPath
        if let builderAction { actions.append(builderAction) }
        for client in pendingClients {
            if isMoving(client), let local = migration(for: client) {
                let ready = installedForAccount(client)
                let title = ready ? "Remove the \(client.displayName) project copy" : "Move \(client.displayName) to my account"
                var details = [ready ? "Verify the existing account integration." : "Install and verify the account skill, hook and shared xq."]
                for path in local.paths ?? [] { details.append("Back up and remove \(path)") }
                if let path = local.config { details.append("Back up and remove only the XcodeQueue hook in \(path)") }
                let destinations = (accountFiles(for: client)?.paths ?? []) + [accountFiles?.helper].compactMap { $0 }
                    + ["~/.local/share/xcodequeue/agents/installed.json"]
                actions.append(PlannedAction(kind: .agent(client), title: title, details: details, files: destinations))
                continue
            }
            let details: [String]
            switch agentScope {
            case .account:
                details = accountFiles(for: client)?.paths ?? ["Skill and hook in your user settings."]
            case .worktree:
                details = ["Project files inside \(root) only. Global agent settings are not touched."]
            }
            actions.append(PlannedAction(kind: .agent(client), title: client.displayName, details: details))
        }
        if installTerminalCommand {
            let plan = terminalPlan
            if !plan.isEmpty {
                actions.append(PlannedAction(kind: .terminal, title: "Use xq in Terminal", details: plan.actions))
            }
        }
        return actions
    }

    private var pendingClients: [AgentClient] {
        AgentClient.allCases.filter {
            (isMoving($0) || (selectedClients.contains($0) && !installedForAccount($0))) && outcomes[$0]?.isSuccess != true
        }
    }

    /// Reasons something chosen will not happen (for example an existing file).
    public var plannedNotes: [String] {
        var notes = installTerminalCommand ? terminalPlan.notes : []
        if pendingClients.contains(where: isMoving) {
            notes.append("Backups go in ~/.local/share/xcodequeue/agents/backups/. Changes to tracked files will appear in Git.")
        }
        for client in pendingClients {
            if isMoving(client) { continue }
            let files = accountFiles(for: client)
            if agentScope == .account, let detail = files?.detail {
                notes.append("\(client.displayName) — \(detail)")
            }
            if agentScope == .account ? localIntegrations.contains(client) : files?.state == .installed {
                notes.append("\(client.displayName) already has files in the other location. Enabling both hooks may run them twice.")
            }
        }
        return notes
    }

    /// The UI groups the shared scope and helper once. Execution keeps one
    /// command and one result per client so conflicts stay independent.
    public var reviewActions: [PlannedAction] {
        let actions = plannedActions
        let agents = actions.filter { if case .agent(let client) = $0.kind { !isMoving(client) } else { false } }
        guard let first = agents.first else { return actions }
        let names = agents.map(\.title).joined(separator: ", ")
        var details = [names]
        var files: [String] = []
        switch agentScope {
        case .account:
            details.append("Includes a shared copy of xq. Review hook trust in each client after setup.")
            if checkingAgents {
                details.append("Checking integration files…")
            } else if let accountFiles, agents.allSatisfy({ !$0.details.isEmpty && $0.details.allSatisfy { $0.hasPrefix("~/") } }) {
                files = agents.flatMap(\.details) + [accountFiles.helper, "~/.local/share/xcodequeue/agents/installed.json"]
            } else {
                details.append("This xq could not list the files. Choose the bundled xq in Advanced to preview them.")
            }
        case .worktree:
            details.append(contentsOf: first.details)
        }
        let group = PlannedAction(kind: first.kind,
                                  title: agentScope == .account ? "Install skills and hooks for my account" : "Install skills and hooks in this worktree",
                                  details: details, files: files)
        return actions.compactMap { action in
            guard case .agent(let client) = action.kind, !isMoving(client) else { return action }
            return action.id == first.id ? group : nil
        }
    }

    public var canConfirm: Bool {
        canRunCLI && scope != nil && !isBusy && registrationIsKnown && builderRefusal == nil
            && (!checkingAgents || agentSelection.clients.isEmpty) && !plannedActions.isEmpty
    }

    /// The queue was read, so the plan knows whether a builder is still needed.
    private var registrationIsKnown: Bool {
        switch registration {
        case .registered, .unregistered: true
        case .unknown, .checking, .unavailable: false
        }
    }

    // MARK: Queue registration

    private func client() throws -> XQClient { try worktreeSettings.makeClient(runner: runnerFactory()) }

    /// Read-only. A later Refresh supersedes an earlier automatic read.
    public func checkQueue() async {
        guard canRunCLI, !isConfirming, activity == nil || activity == .checkingQueue else { return }
        let changed = worktree != SetupWorktree(repositoryPath)
        if changed { targetChanged() }
        guard worktree != nil else {
            registration = .unavailable("Choose an existing Git worktree, then click Refresh.")
            return
        }
        operation = UUID()
        reviewNotice = changed ? "The selected worktree changed. Review its path and the new setup plan before continuing." : nil
        await readQueue(operation)
    }

    private func readQueue(_ request: UUID) async {
        let wasKnown = registrationIsKnown
        activity = .checkingQueue
        registration = .checking
        let next: RegisteredBuilder?
        do {
            next = RegisteredBuilder(try await client().queueStatus())
        } catch let error as XQError where error.isUnregisteredRepository {
            next = nil
        } catch {
            guard targetIsCurrent(request) else { return }
            activity = nil
            // Block confirmation but keep the choice across a transient read
            // failure. Refresh will reconcile it with the last known builder.
            registration = .unavailable((error as? XQError)?.errorDescription ?? error.localizedDescription)
            return
        }
        guard targetIsCurrent(request) else { return }
        activity = nil
        registration = next.map { .registered($0.mode) } ?? .unregistered
        // A fresh registration request is never permission to upgrade a queue
        // that appeared while the sheet was open (or after a partial failure).
        if lastBuilder?.mode != next?.mode || lastBuilder?.path != next?.path {
            switch next?.mode {
            case .pool: builderChoice = .pool
            case .mainWorktree: builderChoice = .mainWorktree
            default: builderChoice = .dedicated
            }
            if !isConfirming {
                queueSetupMessage = nil
                queueSetupError = nil
                if wasKnown || hasRun {
                    reviewNotice = "The builder registration changed. Review the current choices before continuing."
                }
            }
        }
        lastBuilder = next
    }

    private func runQueueSetup(_ initialization: BuilderInitialization, request: UUID) async {
        guard targetIsCurrent(request) else { return }
        activity = .settingUpQueue
        queueSetupMessage = nil; queueSetupError = nil
        do {
            let result = try await client().initialize(initialization)
            guard targetIsCurrent(request) else { return }
            queueSetupMessage = result.stdoutString.trimmingCharacters(in: .whitespacesAndNewlines)
        } catch {
            guard targetIsCurrent(request) else { return }
            var message = (error as? XQError)?.errorDescription ?? error.localizedDescription
            if initialization.choice == .pool && (message.contains("unknown flag") || message.contains("flag provided but not defined")) {
                message += " Choose the bundled xq in Advanced or update your custom xq to support conditional builder pool setup."
            }
            queueSetupError = message
        }
        activity = nil
    }

    // MARK: Agent installation

    /// One client's conflict or failure never stops the next.
    public func installSelected() async {
        guard canRunCLI, !isBusy else { return }
        let request = operation
        let selection = agentSelection
        for client in AgentClient.allCases where selection.clients.contains(client) {
            guard request == operation, selection == agentSelection else { return }
            await runInstall(client, scope: selection.scope, request: request, migration: selection.migrations[client])
        }
    }

    public func install(_ client: AgentClient) async {
        guard canRunCLI, !isBusy else { return }
        await runInstall(client, scope: agentScope, request: operation)
    }

    private func runInstall(_ target: AgentClient, scope: AgentInstallScope, request: UUID, migration token: String? = nil) async {
        guard targetIsCurrent(request), scope == agentScope else { return }
        activity = .installing(target)
        var outcome: InstallOutcome
        do {
            if let token {
                outcome = try await client().migrate(target, token: token)
            } else {
                outcome = try await client().install(target, scope: scope)
            }
        } catch {
            outcome = .notRun(target, scope: scope, message: (error as? XQError)?.errorDescription ?? error.localizedDescription)
            if let token { outcome.arguments = XQSetupCommand.migrate(target, token: token).arguments }
        }
        guard targetIsCurrent(request) else { return }
        activity = nil
        guard scope == agentScope else { return }
        outcomes[target] = outcome
        if outcome.isSuccess {
            switch scope {
            case .worktree: localIntegrations.insert(target)
            case .account:
                accountFiles?.markInstalled(target, migrated: token != nil)
                if token != nil { localIntegrations.remove(target) }
            }
        }
    }

    // MARK: Confirmed setup

    /// Revalidate before init and pass the reviewed condition to the CLI.
    /// A refused pool request stops the plan. Never retry without the guard.
    public func confirm(reviewedTerminal: TerminalCommandStatus? = nil, reviewedAgents: AgentSelection? = nil) async {
        guard canConfirm, targetIsCurrent(operation) else { return }
        let agents = reviewedAgents ?? agentSelection
        guard agents == agentSelection else {
            reviewNotice = "Agent choices changed. Review the installation scope before continuing."
            return
        }
        let reviewed = registration
        let reviewedPath = lastBuilder?.path
        let planned = plannedActions
        let terminalRequest = reviewedTerminal ?? terminalStatus
        let initialization = builderInitialization
        let request = UUID()
        operation = request
        reviewNotice = nil
        isConfirming = true
        defer { if request == operation { isConfirming = false } }

        if let initialization {
            await readQueue(request)
            guard request == operation else { return }
            guard reviewed == registration, initialization == builderInitialization, agents == agentSelection else {
                reviewNotice = "The queue changed or could not be verified. No setup steps ran. Review the queue and try again."
                return
            }
            await runQueueSetup(initialization, request: request)
            guard request == operation else { return }
        }
        let poolRefused = initialization?.choice == .pool && queueSetupError != nil
        if poolRefused && planned.count > 1 {
            reviewNotice = "Pool setup failed. The remaining agent and Terminal changes were skipped. Review the queue before retrying."
        }
        for action in planned where !poolRefused {
            guard request == operation else { return }
            guard agents == agentSelection else {
                reviewNotice = "Agent choices changed. Review the installation scope before continuing."
                return
            }
            switch action.kind {
            case .queue: break
            case .agent(let client):
                await runInstall(client, scope: agents.scope, request: request, migration: agents.migrations[client])
            case .terminal:
                guard targetIsCurrent(request) else { return }
                activity = .settingUpTerminal
                let result = await terminal.apply(reviewed: terminalRequest)
                guard targetIsCurrent(request) else { return }
                terminalOutcome = result
                activity = nil
            }
        }
        guard request == operation else { return }
        hasRun = true
        if !poolRefused { migrations = [:] }
        refreshTerminalStatus()
        await readQueue(request)
        guard request == operation else { return }
        if let initialization {
            guard queueSetupError == nil else { return }
            guard registration == .registered(initialization.choice.mode) else {
                queueSetupError = "xq did not confirm the requested builder. Check xq status and refresh before retrying."
                return
            }
            if initialization == .upgradeToPool {
                guard lastBuilder?.path == reviewedPath, lastBuilder?.safety == .safeToEdit else {
                    reviewNotice = "Two builders are registered, but the original checkout or pause could not be verified. Check xq status before editing or resuming."
                    return
                }
            }
        } else if registration != reviewed {
            reviewNotice = "The builder registration changed during setup. Review the current queue before opening it."
            return
        }
        onApplied?(worktreeSettings)
    }
}
