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
        sync-now --wait --json --local /l --remote /r
        approve-deletes --json --fingerprint seen --local /l --remote /r
        sync-now --wait --json --local /l --remote /r
        service stop --name=nas

        """)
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
