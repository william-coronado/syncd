import Foundation
import Testing
@testable import SyncdKit

@Suite struct DecodingTests {
    @Test func goTimes() throws {
        let base = try #require(parseGoTime("2026-12-23T09:51:26Z"))
        #expect(parseGoTime("2026-12-23T20:51:26+11:00") == base)
        let precise = try #require(parseGoTime("2026-12-23T20:51:26.880526865+11:00"))
        #expect(abs(precise.timeIntervalSince(base) - 0.880526865) < 0.0001)
        #expect(parseGoTime("yesterday") == nil)
    }

    @Test func statusOfAll() throws {
        let json = #"""
        {"version":1,"problems":["bad plist"],"pairs":[{"local":"/l","remote":"/r","state":"refused_deletes","summary":"s",
        "daemon":{"recorded":true,"stale":false},"remote_available":true,"last_full_success":"2026-12-23T09:51:26.5Z","manifest_exists":true,
        "tracked_files":40,"refused_deletes":{"time":"2026-12-23T09:51:26Z","fingerprint":"f1","delete_local":3,"delete_remote":0,"tracked":4,"sample_local":["a"]},
        "failed_operations":0,"health_path":"/h","db_path":"/d","log_path":"/log","state_dir":"/st","service":{"name":"nas","loaded":true}}]}
        """#
        let all = try decodeSyncd(StatusOfAll.self, from: Data(json.utf8))
        let pair = try #require(all.pairs.first)
        #expect(all.problems == ["bad plist"])
        #expect(pair.refusedDeletes?.fingerprint == "f1" && pair.refusedDeletes?.deleteLocal == 3)
        #expect(pair.refusedDeletes?.sampleRemote == nil)
        #expect(pair.trackedFiles == 40 && pair.logPath == "/log" && pair.service?.name == "nas")
        #expect(pair.daemonFlags == ["--local", "/l", "--remote", "/r", "--state-dir", "/st"])
    }

    @Test func deletionsAreReviewedFirst() throws {
        let actions = #"[{"action":"copy_left_to_right","type":"CopyL2R","path":"a"},{"action":"delete_right","type":"DeleteR","path":"z"},{"action":"delete_right","type":"DeleteR","path":"b"}]"#
        let job = try decodeSyncd(JobReport.self, from: Data(report("planned", actions: actions).utf8))
        #expect(job.actionsForReview.map(\.path) == ["b", "z", "a"])
    }

    @Test func linesAcrossChunks() {
        var splitter = LineSplitter()
        #expect(splitter.add(Data("on".utf8)).isEmpty)
        #expect(splitter.add(Data("e\ntwo\nth".utf8)) == [Data("one".utf8), Data("two".utf8)])
        #expect(splitter.add(Data("ree\n\n".utf8)) == [Data("three".utf8), Data()])
    }
}

@Suite struct DeletionRiskTests {
    private func risk(_ counts: String, files: String = #"{"left":10,"right":300}"#) throws -> DeletionRisk {
        DeletionRisk(try decodeSyncd(JobReport.self, from: Data(report("planned", counts: counts, files: files).utf8)))
    }

    @Test func thresholds() throws {
        #expect(try !risk(#"{"copy_left_to_right":900}"#).isLarge)
        #expect(try !risk(#"{"delete_left":5}"#).isLarge) // exactly half
        #expect(try risk(#"{"delete_left":6}"#).isLarge)
        #expect(try !risk(#"{"delete_right":100}"#).isLarge)
        #expect(try risk(#"{"delete_right":101}"#).isLarge)
        // The limit is for the whole plan, not each side.
        #expect(try risk(#"{"delete_left":60,"delete_right":41}"#, files: #"{"left":1000,"right":1000}"#).isLarge)
        #expect(try !risk(#"{"delete_left":60,"delete_right":40}"#, files: #"{"left":1000,"right":1000}"#).isLarge)
        #expect(try risk(#"{"delete_left":2,"delete_right":3}"#).total == 5)
        #expect(try risk(#"{"delete_right":1}"#, files: "null").isLarge) // out of how many is unknown
    }
}

@Suite struct ClientTests {
    @Test func exitStatusesThatAreAnswers() async throws {
        let fake = try FakeSyncd(#"""
        case "$1" in
          status) echo '{"version":1,"pairs":[],"problems":["p"]}'; exit 6;;
          verify) echo '{"status":"different","compared":1,"identical":0,"only_left":["x"],"only_right":[],"mismatched":["y"],"unreadable":[],"skipped":[]}'; exit 4;;
          jobs) echo 'boom' >&2; exit 1;;
          sync-now) echo 'Error: unknown command "sync-now" for "syncd"' >&2; exit 1;;
          restore) echo 'no trash directory at /x' >&2; exit 1;;
        esac
        """#)
        defer { fake.remove() }
        #expect(try await fake.client.statusOfAll().problems == ["p"])
        #expect(try await fake.client.verify(left: "/l", right: "/r", stateDir: nil).mismatched == ["y"])
        await #expect(throws: SyncdError.failed("boom")) { try await fake.client.jobs() }
        await #expect { try await fake.client.syncNow(pair("healthy")) } throws: { $0.localizedDescription.contains("too old") }
        #expect(try await fake.client.trash(root: "/r", stateDir: nil).versions.isEmpty)
    }

    /// Names and paths are the user's: none may be taken for a flag or be
    /// split or expanded by a shell.
    @Test func argumentsArriveAsGiven() async throws {
        let fake = try FakeSyncd(#"printf '%s\n' "$@" > args; echo '{"name":"","left":"","right":"","mode":""}'"#)
        defer { fake.remove() }
        try await fake.client.addJob(SyncJob(name: "--yes", left: "/a b/$(x)", right: "/c;d", mode: "mirror"))
        #expect(fake.text("args") == "jobs\nadd\n--name=--yes\n--left=/a b/$(x)\n--right=/c;d\n--mode=mirror\n--json\n")
    }

    @Test func largeOutputOnBothPipes() async throws {
        let fake = try FakeSyncd(#"head -c 3000000 /dev/zero | tr '\0' e >&2; head -c 3000000 /dev/zero | tr '\0' o; exit 1"#)
        defer { fake.remove() }
        let output = try await runCommand(fake.client.executable, [], timeout: 30)
        #expect(output.stdout.count == 3_000_000 && output.stderr.utf8.count == 3_000_000 && output.status == 1)
    }

    @Test func timeoutDoesNotWaitForTheCommand() async throws {
        let fake = try FakeSyncd("exec sleep 30")
        defer { fake.remove() }
        let started = Date()
        await #expect(throws: SyncdError.timedOut("status")) { try await runCommand(fake.client.executable, ["status"], timeout: 0.3) }
        #expect(Date().timeIntervalSince(started) < 10)
    }

    @Test func cancellingInterruptsTheCommand() async throws {
        let fake = try FakeSyncd("trap 'echo yes > interrupted; exit 1' INT\ntouch ready\nwhile :; do sleep 0.05; done")
        defer { fake.remove() }
        let client = fake.client
        let task = Task { try await client.verify(left: "/l", right: "/r", stateDir: nil) }
        try await eventually { FileManager.default.fileExists(atPath: fake.directory.path + "/ready") }
        task.cancel()
        await #expect(throws: CancellationError.self) { try await task.value }
        #expect(fake.text("interrupted") == "yes\n")
    }

    @Test func missingExecutable() async {
        let client = SyncdClient(executable: URL(fileURLWithPath: "/nonexistent/syncd"))
        await #expect(throws: SyncdError.self) { try await client.jobs() }
    }
}

@Suite struct LocatorTests {
    @Test func prefersTheChoiceAndNeverReplacesIt() throws {
        let fake = try FakeSyncd("")
        defer { fake.remove() }
        let path = fake.client.executable.path
        #expect(SyncdLocator.find(preferred: path)?.path == path)
        #expect(SyncdLocator.find(preferred: path + "-gone") == nil)
        #expect(SyncdLocator.find(preferred: fake.directory.path) == nil) // a directory

        let bin = fake.directory.appendingPathComponent("home/.local/bin")
        try FileManager.default.createDirectory(at: bin, withIntermediateDirectories: true)
        try FileManager.default.copyItem(at: fake.client.executable, to: bin.appendingPathComponent("syncd"))
        #expect(SyncdLocator.find(preferred: "", home: fake.directory.path + "/home")?.path == bin.path + "/syncd")
    }
}

func eventually(isolation: isolated (any Actor)? = #isolation, _ condition: () throws -> Bool) async throws {
    for _ in 0..<1000 {
        if try condition() { return }
        try await Task.sleep(for: .milliseconds(10))
    }
    Issue.record("timed out waiting")
}
