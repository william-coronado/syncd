import Foundation

/// Splits a byte stream into lines, whatever the chunk boundaries.
struct LineSplitter {
    private var pending = Data()

    /// Adds a chunk and returns the lines it completes.
    mutating func add(_ chunk: Data) -> [Data] {
        var lines: [Data] = []
        var rest = chunk[...]
        while let newline = rest.firstIndex(of: 0x0A) {
            pending.append(rest[rest.startIndex..<newline])
            lines.append(pending)
            pending = Data()
            rest = rest[rest.index(after: newline)...]
        }
        pending.append(rest)
        return lines
    }
}

/// The real SyncRun: a `syncd sync --job NAME --events` child process.
public final class SyncProcess: SyncRun, @unchecked Sendable {
    public let events: AsyncThrowingStream<SyncEvent, Error>
    private let process = Process()
    private let input = Pipe()
    private let lock = NSLock() // guards answered
    private var answered = false

    public init(client: SyncdClient, jobName: String) throws {
        let output = Pipe(), errors = Pipe()
        process.executableURL = client.executable
        process.arguments = ["sync", "--events", "--job=" + jobName]
        process.standardInput = input
        process.standardOutput = output
        process.standardError = errors
        // Writing to a child that has exited must fail, not kill the app.
        _ = fcntl(input.fileHandleForWriting.fileDescriptor, F_SETNOSIGPIPE, 1)

        let (stream, continuation) = AsyncThrowingStream.makeStream(of: SyncEvent.self)
        events = stream
        let exited = DispatchSemaphore(value: 0)
        process.terminationHandler = { _ in exited.signal() }
        do {
            try process.run()
        } catch {
            throw SyncdError.failed("syncd could not be started: \(error.localizedDescription)")
        }

        let errorText = ErrorText()
        let errorsRead = DispatchGroup()
        let errorHandle = errors.fileHandleForReading
        DispatchQueue.global().async(group: errorsRead) {
            errorText.set(errorHandle.readDataToEndOfFile())
        }
        // A thread of its own: it blocks for as long as the sync takes.
        let outputHandle = output.fileHandleForReading
        let child = process
        Thread.detachNewThread {
            var splitter = LineSplitter()
            var unreadable: Error?
            while true {
                let chunk = outputHandle.availableData // empty at the end
                if chunk.isEmpty { break }
                for line in splitter.add(chunk) where unreadable == nil {
                    do {
                        continuation.yield(try decodeSyncd(SyncEvent.self, from: line))
                    } catch {
                        // Not understood, so not to be approved either.
                        unreadable = SyncdError.unreadableOutput(String(describing: error))
                        child.interrupt()
                    }
                }
            }
            exited.wait()
            errorsRead.wait()
            if let unreadable {
                continuation.finish(throwing: unreadable)
            } else if child.terminationReason == .exit, child.terminationStatus == 0 || child.terminationStatus == 3 {
                continuation.finish() // 3: done, with unresolved conflicts
            } else {
                continuation.finish(throwing: SyncdError.failed(SyncdClient.message(stderr: errorText.get(), status: child.terminationStatus)))
            }
        }
    }

    public func answer(_ yes: Bool) {
        lock.withLock {
            guard !answered else { return }
            answered = true
            // Closed either way: end of input is itself a no.
            if yes { try? input.fileHandleForWriting.write(contentsOf: Data("yes\n".utf8)) }
            try? input.fileHandleForWriting.close()
        }
    }

    public func interrupt() {
        if process.isRunning { process.interrupt() }
    }
}

private final class ErrorText: @unchecked Sendable {
    private let lock = NSLock()
    private var data = Data()
    func set(_ new: Data) { lock.withLock { data = new } }
    func get() -> String { lock.withLock { String(decoding: data, as: UTF8.self) } }
}
