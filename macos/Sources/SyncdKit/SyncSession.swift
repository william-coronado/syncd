import Foundation

/// One run of `syncd sync --events`: the child process and its events.
/// Deliberately small, so SyncSession can be tested against a fake.
public protocol SyncRun: AnyObject, Sendable {
    /// The events, ending when the process has exited.
    var events: AsyncThrowingStream<SyncEvent, Error> { get }
    /// Answers the plan. False, like closing the input, declines it.
    func answer(_ yes: Bool)
    /// Asks a running sync to stop, as Ctrl-C would.
    func interrupt()
}

/// An interactive sync of one job: scan, show the plan, wait for a yes, run
/// it. What is confirmed is the plan syncd holds, not one recomputed here.
@MainActor
public final class SyncSession: ObservableObject {
    public enum Phase: Equatable {
        case idle
        case scanning
        case awaitingConfirmation(JobReport)
        case running(JobReport, SyncProgress?)
        case finished(JobReport)
        case failed(String)
    }

    @Published public private(set) var phase: Phase = .idle
    /// The user asked to stop this run; stays set once it has ended.
    @Published public private(set) var stopRequested = false

    public let jobName: String
    private var run: SyncRun?
    private let start: @MainActor (String) throws -> SyncRun

    public init(jobName: String, start: @escaping @MainActor (String) throws -> SyncRun) {
        self.jobName = jobName
        self.start = start
    }

    public var isActive: Bool {
        switch phase {
        case .scanning, .awaitingConfirmation, .running: true
        case .idle, .finished, .failed: false
        }
    }

    /// Scans and stops at the plan. Does nothing while a run is under way.
    public func begin() {
        guard !isActive else { return }
        stopRequested = false
        do {
            let run = try start(jobName)
            self.run = run
            phase = .scanning
            Task { await follow(run) }
        } catch {
            phase = .failed(error.localizedDescription)
        }
    }

    public func confirm() {
        guard case .awaitingConfirmation(let plan) = phase else { return }
        phase = .running(plan, nil)
        run?.answer(true)
    }

    /// Declines a waiting plan, or stops a scan or a running sync.
    public func cancel() {
        guard isActive, !stopRequested else { return }
        stopRequested = true
        if case .awaitingConfirmation = phase {
            run?.answer(false)
        } else {
            run?.interrupt()
        }
    }

    /// Follows one run to its end. A run's process outlives its result for a
    /// moment, in which another may begin: from then on this one has no say.
    private func follow(_ run: SyncRun) async {
        var failure = "syncd stopped without reporting a result."
        do {
            for try await event in run.events where run === self.run {
                handle(event)
            }
        } catch {
            failure = error.localizedDescription
        }
        guard run === self.run else { return }
        // A result already shown says more than how the process ended.
        if isActive { phase = .failed(failure) }
        self.run = nil
    }

    private func handle(_ event: SyncEvent) {
        switch (event.event, phase) {
        case ("plan", .scanning):
            guard let plan = event.job else { return }
            phase = .awaitingConfirmation(plan)
            if stopRequested { run?.answer(false) } // asked to stop during the scan
        case ("progress", .running(let plan, _)):
            phase = .running(plan, event.progress)
        case ("result", _):
            if let report = event.job { phase = .finished(report) }
        default:
            break // an event from a newer syncd
        }
    }
}

/// How much a plan deletes. syncd's --max-delete guards unattended runs
/// only: here the person confirming is the guard, so an unusual number of
/// deletions gets a second question.
public struct DeletionRisk: Equatable, Sendable {
    public var left: Int
    public var right: Int
    public var isLarge: Bool

    public init(_ plan: JobReport) {
        left = plan.counts["delete_left"] ?? 0
        right = plan.counts["delete_right"] ?? 0
        func large(_ deletes: Int, of total: Int?) -> Bool {
            // Without a total, any deletion is worth asking about.
            guard let total else { return deletes > 0 }
            return deletes * 2 > total
        }
        isLarge = left + right > 100 || large(left, of: plan.files?.left) || large(right, of: plan.files?.right)
    }

    public var total: Int { left + right }
}
