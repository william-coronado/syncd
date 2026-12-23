import Foundation

/// Everything the menu bar shows, and what its buttons do.
@MainActor
public final class AppModel: ObservableObject {
    public enum Icon: Equatable { case idle, ok, syncing, attention }

    @Published public private(set) var pairs: [PairStatus] = []
    @Published public private(set) var jobs: [SyncJob] = []
    /// Services or status files syncd could not read.
    @Published public private(set) var problems: [String] = []
    /// Why the jobs could not be read; those shown are from before.
    @Published public private(set) var jobsTrouble: String?
    /// Why nothing can be shown: syncd is missing, too old or not answering.
    @Published public private(set) var trouble: String?
    /// The outcome of the last button pressed, if it needs saying.
    @Published public var actionError: String?
    /// Pairs an action is under way for.
    @Published public private(set) var busy: Set<String> = []
    @Published public private(set) var hasLoaded = false

    /// The panel is open: refresh more often.
    public var isPanelOpen = false {
        didSet { if isPanelOpen, !oldValue { Task { await refresh() } } }
    }

    private let makeClient: @MainActor () -> SyncdClient?
    private let notify: @MainActor (AttentionTracker.Notice) -> Void
    private var tracker = AttentionTracker()
    private var refreshing = false
    /// Counts the changes made to the jobs here.
    private var jobsRevision = 0
    private var polling: Task<Void, Never>?
    private var sessions: [String: SyncSession] = [:]

    public init(makeClient: @escaping @MainActor () -> SyncdClient?, notify: @escaping @MainActor (AttentionTracker.Notice) -> Void = { _ in }) {
        self.makeClient = makeClient
        self.notify = notify
    }

    public func client() throws -> SyncdClient {
        guard let client = makeClient() else { throw SyncdError.notFound }
        return client
    }

    public var icon: Icon {
        if trouble != nil || pairs.contains(where: { $0.condition == .attention }) { return .attention }
        if !busy.isEmpty || pairs.contains(where: { $0.cycleRunning != nil }) || sessions.values.contains(where: \.isActive) { return .syncing }
        return pairs.contains { $0.condition == .ok } ? .ok : .idle
    }

    /// Polls until the app ends.
    public func startPolling(idle: Duration = .seconds(10), open: Duration = .seconds(2)) {
        guard polling == nil else { return }
        polling = Task { [weak self] in
            while !Task.isCancelled {
                guard let self else { return }
                await self.refresh()
                try? await Task.sleep(for: self.isPanelOpen ? open : idle)
            }
        }
    }

    /// Reads the pairs and jobs again. One at a time: an unanswered status
    /// must not pile up more of them.
    public func refresh() async {
        guard !refreshing else { return }
        refreshing = true
        defer { refreshing = false }
        let revision = jobsRevision
        do {
            let client = try client()
            async let jobs = Self.result { try await client.jobs() }
            // Each on its own: a config file that cannot be read must not
            // hide the watched pairs, nor the other way round.
            switch await Self.result({ try await client.statusOfAll() }) {
            case .success(let all):
                // Assigned only on a change, so an open panel does not redraw.
                if pairs != all.pairs { pairs = all.pairs }
                if problems != all.problems { problems = all.problems }
                if trouble != nil { trouble = nil }
                tracker.update(all.pairs).forEach(notify)
            case .failure(let error):
                trouble = error.localizedDescription
            }
            let list = await jobs
            // Unless a job was added or removed meanwhile: this is older.
            if revision == jobsRevision { show(list) }
        } catch {
            trouble = error.localizedDescription
        }
        hasLoaded = true
    }

    private nonisolated static func result<T: Sendable>(_ body: @Sendable () async throws -> T) async -> Result<T, Error> {
        do { return .success(try await body()) } catch { return .failure(error) }
    }

    private func show(_ list: Result<[SyncJob], Error>) {
        switch list {
        case .success(let list):
            if jobs != list { jobs = list }
            if jobsTrouble != nil { jobsTrouble = nil }
        case .failure(let error):
            jobsTrouble = error.localizedDescription
        }
    }

    // MARK: Watched pairs

    public func syncNow(_ pair: PairStatus) async {
        await act(on: pair) { client in
            try Self.check(await client.syncNow(pair))
        }
    }

    /// Approves the refusal shown, then has the daemon carry it out.
    public func approve(_ refusal: DeleteRefusal, for pair: PairStatus) async {
        await act(on: pair) { client in
            try await client.approve(refusal, for: pair)
            try Self.check(await client.syncNow(pair))
        }
    }

    public func setService(of pair: PairStatus, running: Bool) async {
        guard let service = pair.service else { return }
        await act(on: pair) { client in
            if running {
                try await client.startService(named: service.name)
            } else {
                try await client.stopService(named: service.name)
            }
        }
    }

    private nonisolated static func check(_ cycle: CycleInfo?) throws {
        // A refusal is no error to report: the pair now offers its review.
        guard let cycle, let result = cycle.result, result != "ok", result != "refused_deletes" else { return }
        throw SyncdError.failed(cycle.error ?? "The sync ended with “\(result)”. See the log for details.")
    }

    private func act(on pair: PairStatus, _ action: (SyncdClient) async throws -> Void) async {
        guard !busy.contains(pair.id) else { return }
        busy.insert(pair.id)
        actionError = nil
        do {
            try await action(try client())
        } catch {
            actionError = "\(pair.name): \(error.localizedDescription)"
        }
        busy.remove(pair.id)
        await refresh()
    }

    // MARK: Jobs

    public func add(_ job: SyncJob) async throws {
        try await client().addJob(job)
        await reloadJobs()
    }

    public func removeJob(named name: String) async throws {
        try await client().removeJob(named: name)
        await reloadJobs()
    }

    private func reloadJobs() async {
        jobsRevision += 1
        let revision = jobsRevision
        guard let client = try? client() else { return }
        let list = await Self.result { try await client.jobs() }
        if revision == jobsRevision { show(list) }
    }

    /// The session for a job, kept so that closing its window does not lose
    /// a sync that is running.
    public func session(for jobName: String) -> SyncSession {
        if let session = sessions[jobName] { return session }
        let session = SyncSession(jobName: jobName) { [weak self] name in
            guard let self else { throw SyncdError.notFound }
            return try SyncProcess(client: self.client(), jobName: name)
        }
        sessions[jobName] = session
        return session
    }

    // MARK: Trash

    /// A folder whose deleted files may be in the trash.
    public struct TrashRoot: Hashable, Identifiable, Sendable {
        public var path: String
        public var stateDir: String?
        public var id: Self { self }
    }

    public var trashRoots: [TrashRoot] {
        var roots: [TrashRoot] = []
        for root in pairs.map({ TrashRoot(path: $0.local, stateDir: $0.stateDir) })
            + jobs.flatMap({ [TrashRoot(path: $0.left), TrashRoot(path: $0.right)] })
        where !roots.contains(root) {
            roots.append(root)
        }
        return roots
    }
}
