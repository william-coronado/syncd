import Foundation

/// What a pair's state means for the person looking at the menu bar.
public enum Condition: Int, Comparable, Sendable {
    /// In sync.
    case ok
    /// Stopped on purpose, or a daemon someone ran by hand and ended.
    case paused
    /// Not known yet; usually settles by itself.
    case unknown
    /// Needs someone.
    case attention

    public static func < (a: Condition, b: Condition) -> Bool { a.rawValue < b.rawValue }
}

extension PairStatus {
    public var condition: Condition {
        switch state {
        case "healthy": .ok
        // Its service is meant to be running, so this is not a pause: the
        // daemon is waiting for the share, or cannot start.
        case "not_running", "never_synced": service?.loaded == true ? .attention : .paused
        case "refused_deletes", "remote_unavailable", "failing", "stale": .attention
        default: .unknown
        }
    }

    public var title: String {
        switch state {
        case "healthy": "In sync"
        case "not_running", "never_synced": service?.loaded == true ? "Waiting to start" : "Not running"
        case "refused_deletes": "Deletions need your approval"
        case "remote_unavailable": "Share unavailable"
        case "failing": "Last sync failed"
        case "stale": "Not responding"
        default: "Status unknown"
        }
    }

    /// A daemon is there to be asked for a sync.
    public var isRunning: Bool {
        !["not_running", "never_synced", "unknown"].contains(state) || cycleRunning != nil
    }

    public var name: String { (local as NSString).lastPathComponent }
}

/// Decides when a change is worth a notification: a pair starts or stops
/// needing attention, and still does at the next look. A share that drops
/// out for a moment is not news.
public struct AttentionTracker: Sendable {
    public struct Notice: Equatable, Sendable {
        public var title: String
        public var body: String
    }

    private struct Seen {
        var announced: String? // the state last reported, nil when well
        var candidate: String?
    }
    private var seen: [String: Seen] = [:]

    public init() {}

    public mutating func update(_ pairs: [PairStatus]) -> [Notice] {
        var notices: [Notice] = []
        for pair in pairs where pair.condition != .unknown {
            let current = pair.condition == .attention ? pair.state : nil
            guard var entry = seen[pair.id] else {
                // The first look sets the baseline; the icon shows it.
                seen[pair.id] = Seen(announced: current, candidate: current)
                continue
            }
            if current != entry.announced, current == entry.candidate {
                entry.announced = current
                if current != nil {
                    notices.append(Notice(title: "\(pair.name): \(pair.title)", body: pair.summary))
                } else if pair.condition == .ok {
                    notices.append(Notice(title: "\(pair.name) is in sync again", body: pair.summary))
                }
            }
            entry.candidate = current
            seen[pair.id] = entry
        }
        let present = Set(pairs.map(\.id))
        seen = seen.filter { present.contains($0.key) }
        return notices
    }
}
