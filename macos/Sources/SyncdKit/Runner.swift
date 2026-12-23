import Foundation

/// How a finished syncd command ended.
public struct CommandOutput: Sendable {
    public var status: Int32
    public var stdout: Data
    public var stderr: String
}

public enum SyncdError: LocalizedError, Equatable {
    case notFound
    case timedOut(String)
    case failed(String)
    case unreadableOutput(String)

    public var errorDescription: String? {
        switch self {
        case .notFound:
            "The syncd command was not found. Choose it in Settings."
        case .timedOut(let command):
            "“syncd \(command)” did not answer in time. The share may be unreachable."
        case .failed(let message):
            message
        case .unreadableOutput(let detail):
            "syncd's answer could not be read. The app and syncd may be of different versions. (\(detail))"
        }
    }
}

/// Finds the syncd executable. An app started from the Finder does not get
/// the shell's PATH, so the usual places are checked by name.
public enum SyncdLocator {
    public static func find(preferred: String, home: String = NSHomeDirectory()) -> URL? {
        if !preferred.isEmpty {
            // An explicit choice that is wrong must not silently fall back
            // to some other version.
            let path = (preferred as NSString).expandingTildeInPath
            return isExecutable(path) ? URL(fileURLWithPath: path) : nil
        }
        return [home + "/.local/bin/syncd", "/opt/homebrew/bin/syncd", "/usr/local/bin/syncd"]
            .first(where: isExecutable)
            .map { URL(fileURLWithPath: $0) }
    }

    private static func isExecutable(_ path: String) -> Bool {
        var isDirectory: ObjCBool = false
        return FileManager.default.fileExists(atPath: path, isDirectory: &isDirectory)
            && !isDirectory.boolValue && FileManager.default.isExecutableFile(atPath: path)
    }
}

/// Runs a command to its end, off the main thread. After `timeout` it is
/// killed and SyncdError.timedOut thrown without waiting for it to exit: a
/// process blocked on a dead share cannot be made to. Cancelling the task
/// interrupts the command, as Ctrl-C would.
func runCommand(_ executable: URL, _ arguments: [String], timeout: TimeInterval?) async throws -> CommandOutput {
    let run = CommandRun(executable: executable, arguments: arguments)
    return try await withTaskCancellationHandler {
        try await withCheckedThrowingContinuation { run.start(timeout: timeout, continuation: $0) }
    } onCancel: {
        run.interrupt()
    }
}

/// One run of a command. The lock guards every mutable property.
private final class CommandRun: @unchecked Sendable {
    private let lock = NSLock()
    private let process = Process()
    private let name: String
    private var continuation: CheckedContinuation<CommandOutput, Error>?
    private var started = false
    private var cancelled = false
    private var stdout = Data()
    private var stderr = Data()

    init(executable: URL, arguments: [String]) {
        process.executableURL = executable
        process.arguments = arguments
        process.standardInput = FileHandle.nullDevice
        name = arguments.first ?? ""
    }

    func start(timeout: TimeInterval?, continuation: CheckedContinuation<CommandOutput, Error>) {
        let out = Pipe(), err = Pipe()
        process.standardOutput = out
        process.standardError = err
        // Both pipes are drained as the command runs, so neither can fill
        // up and block it. The group ends once both close and it exits.
        let ended = DispatchGroup()
        ended.enter()
        process.terminationHandler = { _ in ended.leave() }

        lock.lock()
        if cancelled {
            lock.unlock()
            continuation.resume(throwing: CancellationError())
            return
        }
        do {
            try process.run()
        } catch {
            lock.unlock()
            continuation.resume(throwing: SyncdError.failed("syncd could not be started: \(error.localizedDescription)"))
            return
        }
        self.continuation = continuation
        started = true
        lock.unlock()

        let outHandle = out.fileHandleForReading, errHandle = err.fileHandleForReading
        DispatchQueue.global().async(group: ended) {
            let data = outHandle.readDataToEndOfFile()
            self.lock.withLock { self.stdout = data }
        }
        DispatchQueue.global().async(group: ended) {
            let data = errHandle.readDataToEndOfFile()
            self.lock.withLock { self.stderr = data }
        }
        ended.notify(queue: .global()) {
            let output = self.lock.withLock {
                CommandOutput(status: self.process.terminationStatus, stdout: self.stdout, stderr: String(decoding: self.stderr, as: UTF8.self))
            }
            self.finish(self.lock.withLock { self.cancelled } ? .failure(CancellationError()) : .success(output))
        }
        if let timeout {
            DispatchQueue.global().asyncAfter(deadline: .now() + timeout) {
                guard self.finish(.failure(SyncdError.timedOut(self.name))) else { return }
                kill(self.process.processIdentifier, SIGKILL)
            }
        }
    }

    func interrupt() {
        lock.withLock {
            cancelled = true
            if started, process.isRunning { process.interrupt() }
        }
    }

    /// Delivers the result if none was yet, and reports whether it did.
    @discardableResult
    private func finish(_ result: Result<CommandOutput, Error>) -> Bool {
        let waiting = lock.withLock {
            defer { continuation = nil }
            return continuation
        }
        waiting?.resume(with: result)
        return waiting != nil
    }
}
