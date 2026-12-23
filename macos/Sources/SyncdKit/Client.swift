import Foundation

/// The syncd commands the app uses. Every decision about files is syncd's;
/// this only passes arguments and reads JSON.
public struct SyncdClient: Sendable {
    public let executable: URL

    public init(executable: URL) {
        self.executable = executable
    }

    /// Runs a command that prints JSON. `accepting` are the exit statuses
    /// that mean "ran, and has something to report" rather than "failed".
    private func json<T: Decodable>(_ type: T.Type, _ arguments: [String], accepting: Set<Int32> = [0], timeout: TimeInterval?) async throws -> T {
        let output = try await runCommand(executable, arguments, timeout: timeout)
        try check(output, accepting)
        do {
            return try decodeSyncd(type, from: output.stdout)
        } catch {
            throw SyncdError.unreadableOutput(String(describing: error))
        }
    }

    private func check(_ output: CommandOutput, _ accepting: Set<Int32>) throws {
        guard !accepting.contains(output.status) else { return }
        throw SyncdError.failed(Self.message(stderr: output.stderr, status: output.status))
    }

    /// The error to show for a failed command.
    static func message(stderr: String, status: Int32) -> String {
        let text = stderr.trimmingCharacters(in: .whitespacesAndNewlines)
        if text.contains("unknown command") || text.contains("unknown flag") {
            return "This version of syncd is too old for the app. Update it, then try again."
        }
        return text.isEmpty ? "syncd ended with status \(status)." : text
    }

    /// Commands that only touch local state finish quickly.
    private static let quick: TimeInterval = 15

    public func statusOfAll() async throws -> StatusOfAll {
        try await json(StatusOfAll.self, ["status", "--all", "--json"], accepting: [0, 6], timeout: Self.quick)
    }

    public func jobs() async throws -> [SyncJob] {
        try await json(JobList.self, ["jobs", "list", "--json"], timeout: Self.quick).jobs
    }

    public func addJob(_ job: SyncJob) async throws {
        _ = try await json(SyncJob.self, ["jobs", "add", "--name=" + job.name, "--left=" + job.left, "--right=" + job.right, "--mode=" + job.mode, "--json"], timeout: Self.quick)
    }

    public func removeJob(named name: String) async throws {
        try check(await runCommand(executable, ["jobs", "remove", "--name=" + name], timeout: Self.quick), [0])
    }

    /// Asks the pair's daemon for a cycle and waits for it. Not forever, so
    /// that a cycle stuck on a dead share does not keep the pair's buttons
    /// disabled: the daemon goes on with it, and its status shows that.
    public func syncNow(_ pair: PairStatus) async throws -> CycleInfo? {
        try await json(SyncNowResult.self, ["sync-now", "--wait", "--timeout=10m", "--json"] + pair.daemonFlags, accepting: [0, 6], timeout: 11 * 60).cycle
    }

    /// Approves exactly the refusal that was shown.
    public func approve(_ refusal: DeleteRefusal, for pair: PairStatus) async throws {
        try check(await runCommand(executable, ["approve-deletes", "--json", "--fingerprint", refusal.fingerprint] + pair.daemonFlags, timeout: Self.quick), [0])
    }

    public func stopService(named name: String) async throws {
        try check(await runCommand(executable, ["service", "stop", "--name=" + name], timeout: 60), [0])
    }

    public func startService(named name: String) async throws {
        try check(await runCommand(executable, ["service", "start", "--name=" + name], timeout: 60), [0])
    }

    /// The deleted files kept for one root.
    public func trash(root: String, stateDir: String?) async throws -> TrashListing {
        let output = try await runCommand(executable, ["restore", "--list", "--json", "--root", root] + Self.stateFlags(stateDir), timeout: 60)
        if output.status != 0, output.stderr.contains("no trash directory") {
            return TrashListing(versions: [], networkNote: nil) // nothing was ever deleted
        }
        try check(output, [0])
        do {
            return try decodeSyncd(TrashListing.self, from: output.stdout)
        } catch {
            throw SyncdError.unreadableOutput(String(describing: error))
        }
    }

    /// Restores a version to where it was, or to `destination`. An existing
    /// file is replaced only if asked to; syncd then keeps it in the trash.
    /// Returns where it went.
    public func restore(_ version: TrashVersion, root: String, stateDir: String?, to destination: String? = nil, replacing: Bool = false) async throws -> String {
        var arguments = ["restore", "--json", "--root", root, "--path=" + version.path, "--version=" + version.id] + Self.stateFlags(stateDir)
        if let destination { arguments += ["--to", destination] }
        if replacing { arguments.append("--force") }
        return try await json(RestoreResult.self, arguments, timeout: nil).destination
    }

    /// Compares two trees by content. Reads every file on both sides.
    public func verify(left: String, right: String, stateDir: String?) async throws -> VerifyReport {
        try await json(VerifyReport.self, ["verify", "--json", "--left", left, "--right", right] + Self.stateFlags(stateDir), accepting: [0, 4, 5], timeout: nil)
    }

    private static func stateFlags(_ stateDir: String?) -> [String] {
        stateDir.map { ["--state-dir", $0] } ?? []
    }
}
