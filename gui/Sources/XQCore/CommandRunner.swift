import Foundation

public struct CommandResult: Sendable, Equatable {
    public var exitCode: Int32
    public var stdout: Data
    public var stderr: Data
    /// True if either stream exceeded the capture bound and was cut.
    public var truncated: Bool
    public var timedOut: Bool

    public var stdoutString: String { String(decoding: stdout, as: UTF8.self) }
    public var stderrString: String { String(decoding: stderr, as: UTF8.self) }
}

public protocol CommandRunning: Sendable {
    /// Run `executable` with `arguments` as an argv array. Never through a shell.
    func run(
        executable: URL, arguments: [String], workingDirectory: URL, timeout: TimeInterval
    ) async throws -> CommandResult
}

private final class BoundedBuffer: @unchecked Sendable {
    private let lock = NSLock()
    private var data = Data()
    private var cut = false
    let limit: Int
    init(limit: Int) { self.limit = limit }
    func append(_ chunk: Data) {
        lock.lock(); defer { lock.unlock() }
        let room = limit - data.count
        if room <= 0 { cut = true; return }
        if chunk.count > room { data.append(chunk.prefix(room)); cut = true } else { data.append(chunk) }
    }
    var snapshot: (Data, Bool) { lock.lock(); defer { lock.unlock() }; return (data, cut) }
}

private final class Flag: @unchecked Sendable {
    private let lock = NSLock()
    private var value = false
    func set() { lock.lock(); value = true; lock.unlock() }
    var isSet: Bool { lock.lock(); defer { lock.unlock() }; return value }
}

/// Launches the executable directly with `Process`. Arguments are passed as an
/// array, so no quoting, expansion or shell interpretation occurs.
public struct ProcessCommandRunner: CommandRunning {
    public var captureLimit: Int
    public init(captureLimit: Int = 4 * 1024 * 1024) { self.captureLimit = captureLimit }

    public func run(
        executable: URL, arguments: [String], workingDirectory: URL, timeout: TimeInterval
    ) async throws -> CommandResult {
        let limit = captureLimit
        return try await withCheckedThrowingContinuation { continuation in
            let process = Process()
            process.executableURL = executable
            process.arguments = arguments
            process.currentDirectoryURL = workingDirectory
            let outPipe = Pipe(), errPipe = Pipe()
            process.standardInput = FileHandle.nullDevice
            process.standardOutput = outPipe
            process.standardError = errPipe

            let out = BoundedBuffer(limit: limit), err = BoundedBuffer(limit: limit)
            let group = DispatchGroup()
            let timedOut = Flag()
            for (pipe, buffer) in [(outPipe, out), (errPipe, err)] {
                group.enter()
                pipe.fileHandleForReading.readabilityHandler = { handle in
                    let chunk = handle.availableData
                    if chunk.isEmpty {
                        handle.readabilityHandler = nil
                        group.leave()
                    } else {
                        buffer.append(chunk)
                    }
                }
            }
            process.terminationHandler = { finished in
                group.notify(queue: .global()) {
                    let (o, oCut) = out.snapshot, (e, eCut) = err.snapshot
                    continuation.resume(returning: CommandResult(
                        exitCode: finished.terminationStatus, stdout: o, stderr: e,
                        truncated: oCut || eCut, timedOut: timedOut.isSet))
                }
            }
            do {
                try process.run()
                // Drop the parent's copies of the write ends so readers see EOF.
                try? outPipe.fileHandleForWriting.close()
                try? errPipe.fileHandleForWriting.close()
            } catch {
                outPipe.fileHandleForReading.readabilityHandler = nil
                errPipe.fileHandleForReading.readabilityHandler = nil
                continuation.resume(throwing: error)
                return
            }
            if timeout > 0 {
                DispatchQueue.global().asyncAfter(deadline: .now() + timeout) {
                    if process.isRunning { timedOut.set(); process.terminate() }
                }
            }
        }
    }
}
