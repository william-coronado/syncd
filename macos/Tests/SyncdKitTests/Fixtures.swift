import Foundation
@testable import SyncdKit

/// A stand-in for syncd: a shell script, in a directory of its own.
struct FakeSyncd {
    let directory: URL
    let client: SyncdClient

    init(_ script: String) throws {
        directory = FileManager.default.temporaryDirectory.appendingPathComponent("syncdkit-" + UUID().uuidString)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        let file = directory.appendingPathComponent("syncd")
        try Data(("#!/bin/bash\ncd \"$(dirname \"$0\")\"\n" + script).utf8).write(to: file)
        try FileManager.default.setAttributes([.posixPermissions: 0o755], ofItemAtPath: file.path)
        client = SyncdClient(executable: file)
    }

    func text(_ name: String) -> String {
        (try? String(contentsOf: directory.appendingPathComponent(name), encoding: .utf8)) ?? ""
    }

    func remove() { try? FileManager.default.removeItem(at: directory) }
}

func report(_ status: String, counts: String = "{}", files: String = #"{"left":10,"right":10}"#, actions: String = "[]") -> String {
    #"{"name":"j","left":"/l","right":"/r","mode":"mirror","engine":"fast","status":"\#(status)","dry_run":false,"executed":false,"files":\#(files),"counts":\#(counts),"actions":\#(actions),"conflicts":[],"unresolved":[],"failures":[],"deferred":[],"failed_operations":0}"#
}

func event(_ name: String, _ body: String) -> String {
    #"{"version":1,"event":"\#(name)",\#(body)}"#
}

func pair(_ state: String, loaded: Bool? = true, local: String = "/Users/me/dev") -> PairStatus {
    PairStatus(local: local, remote: "/Volumes/dev", state: state, summary: "why " + state,
               service: loaded.map { PairService(name: "", loaded: $0) })
}
