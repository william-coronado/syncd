import Foundation
import Testing
@testable import SyncdKit

@MainActor @Suite struct SessionTests {
    private func session(_ fake: FakeSyncd) -> SyncSession {
        SyncSession(jobName: "j") { try SyncProcess(client: fake.client, jobName: $0) }
    }

    /// Reads the answer as syncd does, and records it.
    private let interactive = """
    echo '\(event("plan", #""job":"# + report("planned")))'
    read -r answer; echo "$answer" > answer
    if [ "$answer" = yes ]; then
      echo '\(event("progress", #""progress":{"done":1,"total":2,"bytes":5}"#))'
      echo '\(event("someday", #""progress":null"#))'
      echo '\(event("result", #""job":"# + report("completed")))'
    else
      echo '\(event("result", #""job":"# + report("declined")))'
    fi
    """

    private func plan(_ session: SyncSession) async throws -> JobReport {
        try await eventually { session.phase != .scanning }
        guard case .awaitingConfirmation(let plan) = session.phase else {
            Issue.record("phase = \(session.phase)")
            throw CancellationError()
        }
        return plan
    }

    @Test func confirmRunsThePlan() async throws {
        let fake = try FakeSyncd(interactive)
        defer { fake.remove() }
        let session = session(fake)
        session.begin()
        #expect(session.phase == .scanning)
        #expect(try await plan(session).status == "planned")
        #expect(fake.text("answer") == "") // nothing is sent before the user says so
        session.confirm()
        try await eventually { !session.isActive }
        guard case .finished(let report) = session.phase else { Issue.record("phase = \(session.phase)"); return }
        #expect(report.status == "completed")
        #expect(fake.text("answer") == "yes\n")
    }

    @Test func cancelDeclinesThePlan() async throws {
        let fake = try FakeSyncd(interactive)
        defer { fake.remove() }
        let session = session(fake)
        session.begin()
        _ = try await plan(session)
        session.cancel()
        session.confirm() // too late
        try await eventually { !session.isActive }
        guard case .finished(let report) = session.phase else { Issue.record("phase = \(session.phase)"); return }
        #expect(report.status == "declined" && session.stopRequested)
        #expect(fake.text("answer") == "\n")
    }

    @Test func cancelInterruptsARunningSync() async throws {
        let fake = try FakeSyncd("""
        trap 'echo x > interrupted; exit 1' INT
        echo '\(event("plan", #""job":"# + report("planned")))'
        read -r answer
        echo '\(event("progress", #""progress":{"done":0,"total":2,"bytes":0}"#))'
        while :; do sleep 0.05; done
        """)
        defer { fake.remove() }
        let session = session(fake)
        session.begin()
        _ = try await plan(session)
        session.confirm()
        try await eventually { if case .running(_, .some) = session.phase { true } else { false } }
        session.cancel()
        try await eventually { !session.isActive }
        #expect(fake.text("interrupted") == "x\n")
    }

    @Test func failureShowsWhatSyncdSaid() async throws {
        let fake = try FakeSyncd("echo 'job \"j\" not found in config' >&2; exit 1")
        defer { fake.remove() }
        let session = session(fake)
        session.begin()
        try await eventually { !session.isActive }
        #expect(session.phase == .failed("job \"j\" not found in config"))
    }

    /// A plan that cannot be read must not be left waiting for a yes.
    @Test func unreadableEventStopsTheRun() async throws {
        let fake = try FakeSyncd("trap 'exit 1' INT\necho '{\"event\":\"plan\",\"job\":{}}'\nwhile :; do sleep 0.05; done")
        defer { fake.remove() }
        let session = session(fake)
        session.begin()
        try await eventually { !session.isActive }
        guard case .failed(let message) = session.phase else { Issue.record("phase = \(session.phase)"); return }
        #expect(message.contains("could not be read"))
    }
}

/// A run whose events the test sends itself.
private final class ManualRun: SyncRun {
    let events: AsyncThrowingStream<SyncEvent, Error>
    let send: AsyncThrowingStream<SyncEvent, Error>.Continuation
    init() { (events, send) = AsyncThrowingStream.makeStream() }
    func answer(_ yes: Bool) {}
    func interrupt() {}
}

@MainActor @Suite struct RunAgainTests {
    /// The first run's process ends after the second began.
    @Test func anEndedRunDoesNotTouchTheNext() async throws {
        func decoded(_ name: String, _ status: String) throws -> SyncEvent {
            try decodeSyncd(SyncEvent.self, from: Data(event(name, #""job":"# + report(status)).utf8))
        }
        var runs = [ManualRun(), ManualRun()]
        let (first, second) = (runs[0], runs[1])
        let session = SyncSession(jobName: "j") { _ in runs.removeFirst() }
        session.begin()
        first.send.yield(try decoded("result", "no_changes"))
        try await eventually { !session.isActive }
        session.begin()
        first.send.yield(try decoded("result", "failed"))
        first.send.finish(throwing: SyncdError.failed("late"))
        try await Task.sleep(for: .milliseconds(50))
        #expect(session.phase == .scanning)
        second.send.yield(try decoded("plan", "planned"))
        try await eventually { session.phase != .scanning }
        guard case .awaitingConfirmation = session.phase else { Issue.record("phase = \(session.phase)"); return }
        session.confirm()
        second.send.yield(try decoded("result", "completed"))
        second.send.finish()
        try await eventually { !session.isActive }
        guard case .finished(let report) = session.phase else { Issue.record("phase = \(session.phase)"); return }
        #expect(report.status == "completed")
    }
}

@MainActor @Suite struct RestoreTests {
    /// The answer to "Replace it?" is about the file that was asked about,
    /// whatever is selected by then.
    @Test func replacesTheFileThatWasAskedAbout() async throws {
        let fake = try FakeSyncd(#"""
        case "$*" in
          *--list*) echo '{"versions":[{"id":"1","path":"a","size":1,"day":"d","modified":"2026-12-23T09:51:26Z"},{"id":"2","path":"b","size":1,"day":"d","modified":"2026-12-23T09:51:26Z"}]}';;
          *--force*) echo "$@" >> calls; echo '{"destination":"/x/a"}';;
          *) echo "$@" >> calls; echo 'destination exists' >&2; exit 1;;
        esac
        """#)
        defer { fake.remove() }
        let state = RestoreModel(client: { fake.client })
        state.root = AppModel.TrashRoot(path: "/x", stateDir: "/s")
        await state.load()
        state.selection = "1"
        await state.restoreSelected()
        let conflict = try #require(state.conflict)
        #expect(state.isConfirmingReplace && conflict.version.path == "a")
        state.selection = "2"
        state.root = AppModel.TrashRoot(path: "/y")
        await state.replace(conflict)
        #expect(state.message == "Restored to /x/a")
        #expect(fake.text("calls") == """
        restore --json --root /x --path=a --version=1 --state-dir /s
        restore --json --root /x --path=a --version=1 --state-dir /s --force

        """)
    }

    @Test func offersFoldersChosenByHand() {
        let known = [AppModel.TrashRoot(path: "/a", stateDir: "/s")]
        let state = RestoreModel(client: { throw SyncdError.notFound })
        state.choose(folder: "/gone", known: known)
        #expect(state.root?.path == "/gone" && state.roots(known: known).map(\.path) == ["/a", "/gone"])
        state.choose(folder: "/a", known: known) // known: with its state directory
        #expect(state.root == known[0] && state.roots(known: known).count == 2)
    }

    /// Going back to a folder lists it again; the first listing, still on its
    /// way, must not replace the newer one.
    @Test func anOlderListingDoesNotReplaceANewerOne() async throws {
        let fake = try FakeSyncd(#"""
        if [ ! -e first ]; then
          touch first; until [ -e release ]; do sleep 0.02; done
          echo '{"versions":[]}'
        else
          echo '{"versions":[{"id":"1","path":"a","size":1,"day":"d","modified":"2026-12-23T09:51:26Z"}]}'
        fi
        """#)
        defer { fake.remove() }
        let state = RestoreModel(client: { fake.client })
        state.root = AppModel.TrashRoot(path: "/x")
        let first = Task { await state.load() }
        try await eventually { FileManager.default.fileExists(atPath: fake.directory.path + "/first") }
        await state.load()
        #expect(state.listing?.versions.count == 1)
        try Data().write(to: fake.directory.appendingPathComponent("release"))
        await first.value
        #expect(state.listing?.versions.count == 1)
    }

    /// The root changes a moment before its own listing starts: one arriving
    /// in between belongs to the root before.
    @Test func aListingIsNotShownForAnotherFolder() async throws {
        let fake = try FakeSyncd(#"""
        touch first; until [ -e release ]; do sleep 0.02; done
        echo '{"versions":[{"id":"1","path":"a","size":1,"day":"d","modified":"2026-12-23T09:51:26Z"}]}'
        """#)
        defer { fake.remove() }
        let state = RestoreModel(client: { fake.client })
        state.root = AppModel.TrashRoot(path: "/x")
        let first = Task { await state.load() }
        try await eventually { FileManager.default.fileExists(atPath: fake.directory.path + "/first") }
        state.root = AppModel.TrashRoot(path: "/y")
        try Data().write(to: fake.directory.appendingPathComponent("release"))
        await first.value
        #expect(state.listing == nil)
    }

    /// Only a folder chosen by hand may have its trash somewhere else.
    @Test func saysWhereItLooked() {
        let state = RestoreModel(client: { throw SyncdError.notFound })
        let known = [AppModel.TrashRoot(path: "/a")]
        state.choose(folder: "/a", known: known)
        #expect(!state.emptyNote.contains("--state-dir"))
        state.choose(folder: "/gone", known: known)
        #expect(state.emptyNote.contains("--state-dir"))
    }
}

@Suite struct ConditionTests {
    @Test func conditions() {
        #expect(pair("healthy").condition == .ok)
        #expect(pair("not_running", loaded: true).condition == .attention)
        #expect(pair("not_running", loaded: false).condition == .paused)
        #expect(pair("not_running", loaded: nil).condition == .paused)
        #expect(pair("refused_deletes").condition == .attention)
        #expect(pair("a_state_from_the_future").condition == .unknown)
        #expect(!pair("not_running").isRunning && pair("failing").isRunning)
    }

    @Test func noticesOnlyLastingChanges() {
        var tracker = AttentionTracker()
        func see(_ state: String) -> [String] { tracker.update([pair(state)]).map(\.title) }
        #expect(see("healthy") == [])
        #expect(see("failing") == []) // may be a blip
        #expect(see("healthy") == [])
        #expect(see("failing") == [])
        #expect(see("unknown") == []) // says nothing either way
        #expect(see("failing") == ["dev: Last sync failed"])
        #expect(see("failing") == [])
        #expect(see("refused_deletes") == [])
        #expect(see("refused_deletes") == ["dev: Deletions need your approval"])
        #expect(see("healthy") == [])
        #expect(see("healthy") == ["dev is in sync again"])
        #expect(see("healthy") == [])
    }

    @Test func aProblemAtLaunchIsShownNotAnnounced() {
        var tracker = AttentionTracker()
        #expect(tracker.update([pair("failing")]).isEmpty)
        #expect(tracker.update([pair("failing")]).isEmpty)
    }
}

@Suite struct PairServiceTests {
    /// A service whose state is unknown can be told either.
    @Test func whatItCanBeTold() throws {
        func service(_ json: String) throws -> PairService { try decodeSyncd(PairService.self, from: Data(json.utf8)) }
        let loaded = try service(#"{"name":"","loaded":true,"state":"loaded"}"#)
        #expect(loaded.canStop && !loaded.canStart)
        let stopped = try service(#"{"name":"","loaded":false}"#) // from an older syncd
        #expect(!stopped.canStop && stopped.canStart)
        let unknown = try service(#"{"name":"","loaded":false,"state":"unknown"}"#)
        #expect(unknown.canStop && unknown.canStart)
    }
}

@MainActor @Suite struct AppModelTests {
    private let watched = #"""
    case "$1 $2" in
      "status --all") echo '{"version":1,"problems":[],"pairs":[{"local":"/l","remote":"/r","state":"healthy","summary":"ok","service":{"name":"nas","loaded":true}}]}';;
      "jobs list") echo '{"config":"c","jobs":[{"name":"photos","left":"/l","right":"/p","mode":"update"}]}';;
      *) echo "$@" >> calls
    """#

    @Test func refreshThenAct() async throws {
        let fake = try FakeSyncd(watched + "\n" + #"""
         case "$1" in
           sync-now)
             result=refused_deletes; grep -q approve calls && result=failed
             echo '{"local":"/l","remote":"/r","request_id":"i","cycle":{"kind":"full","started":"2026-12-23T09:51:26Z","result":"'$result'","error":"disk full"}}'; exit 6;;
           *) echo '{}';;
         esac;;
        esac
        """#)
        defer { fake.remove() }
        let model = AppModel(makeClient: { fake.client })
        #expect(model.icon == .idle && !model.hasLoaded)
        await model.refresh()
        #expect(model.trouble == nil && model.icon == .ok && model.jobs.map(\.name) == ["photos"])
        #expect(model.trashRoots.map(\.path) == ["/l", "/p"]) // each folder once

        let pair = try #require(model.pairs.first)
        await model.syncNow(pair)
        #expect(model.actionError == nil && model.busy.isEmpty) // the pair shows a refusal itself

        let refusal = DeleteRefusal(time: .now, fingerprint: "seen", deleteLocal: 1, deleteRemote: 0, tracked: 2)
        await model.approve(refusal, for: pair)
        #expect(model.actionError == "l: disk full")
        await model.setService(of: pair, running: false)
        #expect(fake.text("calls") == """
        sync-now --wait --timeout=10m --json --local /l --remote /r
        approve-deletes --json --fingerprint seen --local /l --remote /r
        sync-now --wait --timeout=10m --json --local /l --remote /r
        service stop --name=nas

        """)
    }

    /// A broken config file says so, and leaves the pairs alone.
    @Test func jobsFailureKeepsThePairs() async throws {
        let fake = try FakeSyncd(#"""
        case "$1 $2" in
          "status --all") echo '{"version":1,"problems":[],"pairs":[{"local":"/l","remote":"/r","state":"healthy","summary":"ok"}]}';;
          "jobs list") [ -e fixed ] || { echo 'bad config' >&2; exit 1; }; echo '{"config":"c","jobs":[]}';;
        esac
        """#)
        defer { fake.remove() }
        let model = AppModel(makeClient: { fake.client })
        await model.refresh()
        #expect(model.pairs.count == 1 && model.trouble == nil && model.jobsTrouble == "bad config")
        try Data().write(to: fake.directory.appendingPathComponent("fixed"))
        await model.refresh()
        #expect(model.jobsTrouble == nil)
    }

    /// A refresh that read the jobs before one was added must not undo it.
    @Test func refreshDoesNotBringBackOlderJobs() async throws {
        let fake = try FakeSyncd(#"""
        case "$1 $2" in
          "status --all") echo '{"version":1,"problems":[],"pairs":[]}';;
          "jobs add") touch added; echo '{"name":"n","left":"/l","right":"/r","mode":"update"}';;
          "jobs list")
            if [ -e added ]; then echo '{"config":"c","jobs":[{"name":"n","left":"/l","right":"/r","mode":"update"}]}'
            else touch listing; until [ -e release ]; do sleep 0.02; done; echo '{"config":"c","jobs":[]}'; fi;;
        esac
        """#)
        defer { fake.remove() }
        let model = AppModel(makeClient: { fake.client })
        let refresh = Task { await model.refresh() }
        try await eventually { FileManager.default.fileExists(atPath: fake.directory.path + "/listing") }
        try await model.add(SyncJob(name: "n", left: "/l", right: "/r", mode: "update"))
        #expect(model.jobs.map(\.name) == ["n"])
        try Data().write(to: fake.directory.appendingPathComponent("release"))
        await refresh.value
        #expect(model.jobs.map(\.name) == ["n"])
    }

    @Test func missingSyncdIsTrouble() async {
        let model = AppModel(makeClient: { nil })
        await model.refresh()
        #expect(model.icon == .attention && model.trouble?.contains("Settings") == true)
    }

    /// If the approval is refused as out of date, no sync is asked for.
    @Test func staleApprovalStopsThere() async throws {
        let fake = try FakeSyncd(watched + "; echo 'the refused deletions have changed' >&2; exit 1;;\nesac")
        defer { fake.remove() }
        let model = AppModel(makeClient: { fake.client })
        await model.refresh()
        await model.approve(DeleteRefusal(time: .now, fingerprint: "old", deleteLocal: 1, deleteRemote: 0, tracked: 2), for: try #require(model.pairs.first))
        #expect(model.actionError?.contains("changed") == true)
        #expect(!fake.text("calls").contains("sync-now"))
    }
}

/// Against the real syncd, when SYNCD_BIN names one: the shapes above are
/// only as good as their match with it.
@MainActor @Suite(.enabled(if: ProcessInfo.processInfo.environment["SYNCD_BIN"] != nil))
struct RealSyncdTests {
    @Test func jobFromPlanToRestore() async throws {
        let binary = try #require(ProcessInfo.processInfo.environment["SYNCD_BIN"])
        // A HOME of its own keeps the user's jobs and state out of it.
        let fake = try FakeSyncd("export HOME=\"$PWD/home\"; mkdir -p home\nexec '\(binary)' \"$@\"\n")
        defer { fake.remove() }
        let left = fake.directory.appendingPathComponent("left"), right = fake.directory.appendingPathComponent("right")
        for (dir, name) in [(left, "a"), (left, "b"), (right, "old")] {
            try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
            try Data(name.utf8).write(to: dir.appendingPathComponent(name))
        }
        let model = AppModel(makeClient: { fake.client })
        try await model.add(SyncJob(name: "my job", left: left.path, right: right.path, mode: "mirror"))
        await model.refresh()
        #expect(model.trouble == nil && model.jobs.count == 1 && model.pairs.isEmpty)

        let session = model.session(for: "my job")
        session.begin()
        try await eventually { session.phase != .scanning }
        guard case .awaitingConfirmation(let plan) = session.phase else { Issue.record("phase = \(session.phase)"); return }
        #expect(plan.actionsForReview.map(\.path) == ["old", "a", "b"])
        #expect(DeletionRisk(plan).isLarge) // the only file on the right
        session.confirm()
        try await eventually { !session.isActive }
        guard case .finished(let done) = session.phase else { Issue.record("phase = \(session.phase)"); return }
        #expect(done.status == "completed")

        let trashed = try #require(try await fake.client.trash(root: right.path, stateDir: nil).versions.first)
        #expect(trashed.path == "old")
        _ = try await fake.client.restore(trashed, root: right.path, stateDir: nil)
        #expect(FileManager.default.fileExists(atPath: right.path + "/old"))
        let compared = try await fake.client.verify(left: left.path, right: right.path, stateDir: nil)
        #expect(compared.status == "different" && compared.onlyRight == ["old"] && compared.identical == 2)
        try await model.removeJob(named: "my job")
        #expect(model.jobs.isEmpty)
    }
}
