import Foundation

// What syncd prints with --json and --events. Only the fields the app uses
// are declared. States and actions stay strings, so a newer syncd can add
// one without breaking the app.

/// One planned operation.
public struct PlanAction: Codable, Hashable, Sendable, Identifiable {
    public var action: String
    public var path: String
    public var from: String?

    public var id: String { action + "\u{0}" + path }
    public var isDeletion: Bool { action == "delete_left" || action == "delete_right" }
}

public struct FailedAction: Codable, Hashable, Sendable {
    public var action: String
    public var path: String
    public var error: String
}

public struct SideCounts: Codable, Hashable, Sendable {
    public var left: Int
    public var right: Int
}

/// A sync job's plan or outcome.
public struct JobReport: Codable, Hashable, Sendable {
    public var name: String
    public var left: String
    public var right: String
    public var mode: String
    public var status: String
    public var error: String?
    public var files: SideCounts?
    public var counts: [String: Int]
    public var actions: [PlanAction]
    public var conflicts: [String]
    public var unresolved: [String]
    public var failures: [FailedAction]
    public var deferred: [PlanAction]

    /// Deletions first, since they are what needs a look, then by path.
    public var actionsForReview: [PlanAction] {
        actions.sorted { ($0.isDeletion ? 0 : 1, $0.path, $0.action) < ($1.isDeletion ? 0 : 1, $1.path, $1.action) }
    }
}

public struct SyncProgress: Codable, Hashable, Sendable {
    public var done: Int
    public var total: Int
    public var bytes: Int64
}

/// One line of `syncd sync --events`.
public struct SyncEvent: Codable, Hashable, Sendable {
    public var event: String
    public var job: JobReport?
    public var progress: SyncProgress?
}

/// A job in the config file.
public struct SyncJob: Codable, Hashable, Sendable, Identifiable {
    public var name: String
    public var left: String
    public var right: String
    public var mode: String

    public var id: String { name }

    public init(name: String, left: String, right: String, mode: String) {
        self.name = name
        self.left = left
        self.right = right
        self.mode = mode
    }
}

struct JobList: Codable {
    var jobs: [SyncJob]
}

public struct CycleInfo: Codable, Hashable, Sendable {
    public var kind: String
    public var started: Date
    public var finished: Date?
    public var result: String?
    public var error: String?
}

/// The deletions a daemon refused to make.
public struct DeleteRefusal: Codable, Hashable, Sendable {
    public var time: Date
    public var fingerprint: String
    public var deleteLocal: Int
    public var deleteRemote: Int
    public var tracked: Int
    public var sampleLocal: [String]?
    public var sampleRemote: [String]?

    enum CodingKeys: String, CodingKey {
        case time, fingerprint, tracked
        case deleteLocal = "delete_local"
        case deleteRemote = "delete_remote"
        case sampleLocal = "sample_local"
        case sampleRemote = "sample_remote"
    }
}

public struct PairService: Codable, Hashable, Sendable {
    public var name: String
    public var loaded: Bool
    /// "loaded", "stopped", or "unknown" if the service manager did not say.
    public var state: String?

    /// Whether starting it makes sense; if it may be either, both do.
    public var canStart: Bool { !loaded }
    public var canStop: Bool { loaded || state == "unknown" }
}

/// One watched pair, from `syncd status --all`.
public struct PairStatus: Codable, Hashable, Sendable, Identifiable {
    public var local: String
    public var remote: String
    public var state: String
    public var summary: String
    public var lastFullSuccess: Date?
    public var lastCycle: CycleInfo?
    public var cycleRunning: CycleInfo?
    public var trackedFiles: Int?
    public var refusedDeletes: DeleteRefusal?
    public var logPath: String?
    public var stateDir: String?
    public var lockPath: String?
    public var service: PairService?

    public var id: String { [local, remote, stateDir ?? "", lockPath ?? ""].joined(separator: "\u{0}") }

    enum CodingKeys: String, CodingKey {
        case local, remote, state, summary, service
        case lastFullSuccess = "last_full_success"
        case lastCycle = "last_cycle"
        case cycleRunning = "cycle_running"
        case trackedFiles = "tracked_files"
        case refusedDeletes = "refused_deletes"
        case logPath = "log_path"
        case stateDir = "state_dir"
        case lockPath = "lock_path"
    }

    /// The flags that address this pair's daemon.
    var daemonFlags: [String] {
        var flags = ["--local", local, "--remote", remote]
        if let stateDir { flags += ["--state-dir", stateDir] }
        if let lockPath { flags += ["--lock-path", lockPath] }
        return flags
    }
}

public struct StatusOfAll: Codable, Hashable, Sendable {
    public var pairs: [PairStatus]
    public var problems: [String]
}

struct SyncNowResult: Codable {
    var cycle: CycleInfo?
}

/// A deleted file syncd kept.
public struct TrashVersion: Codable, Hashable, Sendable, Identifiable {
    public var id: String
    public var day: String
    public var time: String?
    public var path: String
    public var size: Int64
    public var modified: Date
}

public struct TrashListing: Codable, Hashable, Sendable {
    public var versions: [TrashVersion]
    public var networkNote: String?

    enum CodingKeys: String, CodingKey {
        case versions
        case networkNote = "network_note"
    }
}

struct RestoreResult: Codable {
    var destination: String
}

public struct VerifyIssue: Codable, Hashable, Sendable {
    public var path: String
    public var reason: String?
}

public struct VerifyReport: Codable, Hashable, Sendable {
    public var status: String
    public var compared: Int
    public var identical: Int
    public var onlyLeft: [String]
    public var onlyRight: [String]
    public var mismatched: [String]
    public var unreadable: [VerifyIssue]
    /// Entries syncd never syncs, such as symbolic links.
    public var skipped: [VerifyIssue]

    enum CodingKeys: String, CodingKey {
        case status, compared, identical, mismatched, unreadable, skipped
        case onlyLeft = "only_left"
        case onlyRight = "only_right"
    }
}

/// Decodes syncd's JSON. Go writes times with as many fraction digits as
/// they need, which Foundation's ISO 8601 strategy does not accept.
public func decodeSyncd<T: Decodable>(_ type: T.Type, from data: Data) throws -> T {
    let decoder = JSONDecoder()
    decoder.dateDecodingStrategy = .custom { decoder in
        let container = try decoder.singleValueContainer()
        let text = try container.decode(String.self)
        guard let date = parseGoTime(text) else {
            throw DecodingError.dataCorruptedError(in: container, debugDescription: "not an RFC 3339 time: \(text)")
        }
        return date
    }
    return try decoder.decode(type, from: data)
}

func parseGoTime(_ text: String) -> Date? {
    var whole = text
    var fraction = 0.0
    if let dot = text.firstIndex(of: ".") {
        let digits = text[text.index(after: dot)...].prefix { $0.isASCII && $0.isNumber }
        fraction = Double("0." + digits) ?? 0
        whole.removeSubrange(dot..<digits.endIndex)
    }
    return (try? Date(whole, strategy: .iso8601)).map { $0.addingTimeInterval(fraction) }
}
