import Foundation

/// Directory identity is independent of the queue. Linked worktrees can
/// share a queue and still be distinct working directories for xq.
func repositoryDirectory(_ path: String) -> String? {
    guard path.hasPrefix("/") else { return nil }
    let url = URL(fileURLWithPath: path).resolvingSymlinksInPath()
    let info = try? url.resourceValues(forKeys: [.isDirectoryKey, .isAliasFileKey])
    if info?.isDirectory == true { return url.path }
    // The open panel resolves Finder aliases. Paths pasted in Settings can
    // also name one, and resolving it must never mount a volume or prompt.
    guard info?.isAliasFile == true,
          let target = try? URL(resolvingAliasFileAt: url, options: [.withoutUI, .withoutMounting])
            .resolvingSymlinksInPath(),
          (try? target.resourceValues(forKeys: [.isDirectoryKey]).isDirectory) == true else { return nil }
    return target.path
}

public struct RecentRepository: Identifiable, Equatable, Sendable {
    public let path: String
    public let title: String
    public let isCurrent: Bool
    public var id: String { path }

    private static let key = "xq.recentRepositories"
    private static let limit = 8

    static func remember(_ directory: String, previous: String?, in defaults: UserDefaults) {
        let saved = defaults.stringArray(forKey: key)
        // On the first switch after upgrading, retain the previously saved
        // directory. An explicitly cleared list stays empty until a new choice.
        var paths = saved ?? []
        if saved == nil, let previous, let prior = repositoryDirectory(previous) {
            paths.append(prior)
        }
        paths.removeAll { $0 == directory }
        paths.insert(directory, at: 0)
        paths = Array(paths.prefix(limit))
        if paths != saved { defaults.set(paths, forKey: key) }
    }

    public static func clear(in defaults: UserDefaults = .standard) {
        defaults.set([String](), forKey: key)
    }

    /// Keep unavailable volumes in the menu without probing them on each
    /// refresh. A selection is checked again before changing the current queue.
    public static func load(current: String, from defaults: UserDefaults = .standard) -> [Self] {
        guard let paths = defaults.stringArray(forKey: key), !paths.isEmpty else { return [] }
        let selected = paths.contains(current) ? current : repositoryDirectory(current) ?? current
        var seen = Set<String>()
        let folders = paths.prefix(limit)
            .filter { $0.hasPrefix("/") && seen.insert($0).inserted }
            .map { URL(fileURLWithPath: $0, isDirectory: true) }
        return folders.map { folder in
            let name = folder.lastPathComponent
            let others = folders.filter { $0 != folder && $0.lastPathComponent == name }
            var title = name
            if !others.isEmpty {
                // Use only as much of the parent path as distinguishes these folders.
                let parent = folder.deletingLastPathComponent().pathComponents
                var depth = 1
                while depth < parent.count && others.contains(where: {
                    $0.deletingLastPathComponent().pathComponents.suffix(depth) == parent.suffix(depth)
                }) { depth += 1 }
                title += " — " + NSString.path(withComponents: Array(parent.suffix(depth)))
            }
            return Self(path: folder.path, title: title, isCurrent: folder.path == selected)
        }
    }
}

extension QueueViewModel {
    /// A running build belongs to xq and can be left alone. A queue control
    /// or confirmation belongs to the window and must finish in its context.
    public var canSwitchRepository: Bool {
        cleanup == .idle && pendingConfirmation == nil && !actionInFlight
    }

    public func openRepository(at path: String, defaults: UserDefaults = .standard) throws {
        guard canSwitchRepository, path != settings.repositoryPath else { return }
        guard let directory = repositoryDirectory(path) else { throw XQError.repositoryUnavailable(path: path) }
        guard directory != repositoryDirectory(settings.repositoryPath) else { return }
        var chosen = settings
        chosen.repositoryPath = directory
        updateSettings(chosen.save(to: defaults, repositoryOnly: true))
    }
}

/// Bind the toolbar and its menu to the queue they displayed. The task for a
/// click can start after another repository or executable has been selected.
@MainActor
public struct QueueDispatchControls {
    private let model: QueueViewModel
    private let target: GUISettings

    public init(_ model: QueueViewModel) {
        self.model = model
        target = model.settings
    }

    public var isCurrent: Bool { model.settings == target }
    private var canAct: Bool { isCurrent && model.canSwitchRepository && model.connectionError == nil }

    public func pause() async {
        guard canAct, model.canPause else { return }
        await model.pause()
    }

    public func resume() async {
        guard canAct, model.canResume else { return }
        await model.resume()
    }

    public func requestAbortAndPause() {
        guard canAct else { return }
        model.requestAbortAndPause()
    }
}
