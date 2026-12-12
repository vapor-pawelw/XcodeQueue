import Foundation
@testable import XQCore

/// A temporary directory holding a copy of fake-xq.sh plus canned responses.
/// The directory name contains a space to prove the executable path is not
/// shell-split.
struct FakeCLI {
    let directory: URL
    var executable: URL { directory.appendingPathComponent("fake xq.sh") }
    var repository: URL { directory.appendingPathComponent("repo dir", isDirectory: true) }

    init() throws {
        directory = FileManager.default.temporaryDirectory
            .appendingPathComponent("xq gui test \(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: repository, withIntermediateDirectories: true)
        let script = Bundle.module.url(forResource: "fake-xq", withExtension: "sh")!
        try FileManager.default.copyItem(at: script, to: executable)
        try FileManager.default.setAttributes([.posixPermissions: 0o755], ofItemAtPath: executable.path)
    }

    func cleanUp() { try? FileManager.default.removeItem(at: directory) }

    func fixture(_ name: String) throws -> Data {
        let url = Bundle.module.resourceURL!.appendingPathComponent("Fixtures/\(name).json")
        return try Data(contentsOf: url)
    }

    /// Install a bundled contract fixture, optionally rewritten, as a response.
    func setStatus(_ fixtureName: String, as file: String = "status.json",
                   transform: (inout [String: Any]) -> Void = { _ in }) throws {
        var object = try JSONSerialization.jsonObject(with: fixture(fixtureName)) as! [String: Any]
        transform(&object)
        try JSONSerialization.data(withJSONObject: object, options: [.sortedKeys])
            .write(to: directory.appendingPathComponent(file))
    }

    func write(_ text: String, as file: String) throws {
        try text.write(to: directory.appendingPathComponent(file), atomically: true, encoding: .utf8)
    }

    /// Invocations recorded by the fake, each as its argument list.
    func calls() -> [[String]] {
        guard let log = try? String(contentsOf: directory.appendingPathComponent("calls.log"), encoding: .utf8) else { return [] }
        var result: [[String]] = []
        var current: [String] = []
        for line in log.split(separator: "\n", omittingEmptySubsequences: false) {
            if line == "--" { result.append(current); current = [] }
            else if line.hasPrefix("arg:") { current.append(String(line.dropFirst(4))) }
        }
        return result
    }

    func cwds() -> [String] {
        guard let log = try? String(contentsOf: directory.appendingPathComponent("calls.log"), encoding: .utf8) else { return [] }
        return log.split(separator: "\n").filter { $0.hasPrefix("cwd:") }.map { String($0.dropFirst(4)) }
    }

    var settings: GUISettings {
        GUISettings(cliPath: executable.path, repositoryPath: repository.path)
    }

    func client() -> XQClient { XQClient(executable: executable, repository: repository) }

    @MainActor func viewModel(now: @escaping @Sendable () -> Date = { Date() }) -> QueueViewModel {
        QueueViewModel(settings: settings, now: now)
    }
}

extension FakeCLI {
    /// The minimal layout recognized by Git, including when a parent
    /// repository exists. An empty .git directory is skipped by discovery.
    static func initializeGit(at directory: URL) throws {
        let marker = directory.appendingPathComponent(".git")
        for name in ["objects", "refs"] {
            try FileManager.default.createDirectory(at: marker.appendingPathComponent(name),
                                                    withIntermediateDirectories: true)
        }
        try "ref: refs/heads/main\n".write(to: marker.appendingPathComponent("HEAD"), atomically: true, encoding: .utf8)
    }

    static func controlQueue() throws -> FakeCLI {
        let cli = try FakeCLI()
        try initializeGit(at: cli.repository)
        return cli
    }
}
