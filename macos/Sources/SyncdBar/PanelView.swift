import SwiftUI
import SyncdKit

/// What the menu bar item shows when clicked.
struct PanelView: View {
    @ObservedObject var model: AppModel
    @Environment(\.openWindow) private var openWindow
    @Environment(\.openSettings) private var openSettings

    var body: some View {
        VStack(alignment: .leading, spacing: 10) {
            if let trouble = model.trouble {
                Label(trouble, systemImage: "exclamationmark.triangle.fill")
                    .foregroundStyle(.red)
                    .fixedSize(horizontal: false, vertical: true)
            }
            if !model.pairs.isEmpty {
                SectionTitle("Watched")
                ForEach(model.pairs) { PairRow(model: model, pair: $0) }
            }
            if !model.jobs.isEmpty {
                SectionTitle("Jobs")
                ForEach(model.jobs) { JobRow(job: $0) }
            }
            if let trouble = model.jobsTrouble {
                Text("The jobs could not be read: \(trouble)").font(.caption).foregroundStyle(.red)
                    .fixedSize(horizontal: false, vertical: true)
            }
            if model.hasLoaded, model.trouble == nil, model.jobsTrouble == nil, model.pairs.isEmpty, model.jobs.isEmpty {
                Text("Nothing to sync yet. Add a job in Settings, or watch a folder with “syncd service install”.")
                    .foregroundStyle(.secondary)
                    .fixedSize(horizontal: false, vertical: true)
            }
            ForEach(model.problems, id: \.self) { problem in
                Text(problem).font(.caption).foregroundStyle(.secondary).lineLimit(3)
            }
            if let error = model.actionError {
                HStack(alignment: .top) {
                    Text(error).foregroundStyle(.red).textSelection(.enabled)
                        .fixedSize(horizontal: false, vertical: true)
                    Spacer()
                    Button("Dismiss", systemImage: "xmark") { model.actionError = nil }
                        .labelStyle(.iconOnly).buttonStyle(.borderless)
                }
                .font(.callout)
            }
            Divider()
            HStack {
                Button("Restore…") { openWindow.front(WindowID.restore) }
                Spacer()
                Button("Settings…") {
                    openSettings()
                    NSApp.activate(ignoringOtherApps: true)
                }
                Button("Quit") { NSApp.terminate(nil) }
            }
        }
        .padding(12)
        .frame(width: 340)
        .onAppear { model.isPanelOpen = true }
        .onDisappear { model.isPanelOpen = false }
    }
}

private struct SectionTitle: View {
    let text: String
    init(_ text: String) { self.text = text }
    var body: some View {
        Text(text).font(.caption).bold().foregroundStyle(.secondary)
    }
}

private struct PairRow: View {
    @ObservedObject var model: AppModel
    let pair: PairStatus
    @Environment(\.openWindow) private var openWindow

    private var isBusy: Bool { model.busy.contains(pair.id) || pair.cycleRunning != nil }

    var body: some View {
        HStack(alignment: .top, spacing: 8) {
            Image(systemName: pair.condition.symbol)
                .foregroundStyle(pair.condition.color)
                .accessibilityHidden(true)
            VStack(alignment: .leading, spacing: 2) {
                Text(pair.name).bold().help("\(pair.local) ↔ \(pair.remote)")
                Text(pair.title).font(.callout)
                if let date = pair.lastFullSuccess {
                    Text("Last in sync \(date, format: .relative(presentation: .named))")
                        .font(.caption).foregroundStyle(.secondary)
                }
                if let refusal = pair.refusedDeletes {
                    Text("syncd stopped before deleting \(refusal.deleteLocal + refusal.deleteRemote) of \(refusal.tracked) files.")
                        .font(.caption).foregroundStyle(.secondary)
                } else if pair.condition == .attention || pair.condition == .unknown {
                    Text(pair.summary).font(.caption).foregroundStyle(.secondary)
                        .lineLimit(4).help(pair.summary)
                }
                if pair.refusedDeletes != nil {
                    Button("Review deletions…") { openWindow.front(WindowID.approve, pair.id) }
                        .controlSize(.small)
                }
            }
            Spacer(minLength: 4)
            if isBusy { ProgressView().controlSize(.small).accessibilityLabel("Syncing") }
            Button("Sync now") { Task { await model.syncNow(pair) } }
                .disabled(!pair.isRunning || model.busy.contains(pair.id))
            Menu("More", systemImage: "ellipsis.circle") { menu }
                .labelStyle(.iconOnly).menuStyle(.borderlessButton).menuIndicator(.hidden).fixedSize()
        }
    }

    @ViewBuilder private var menu: some View {
        Button("Compare both sides…") {
            openWindow.front(WindowID.verify, PairRoots(left: pair.local, right: pair.remote, stateDir: pair.stateDir))
        }
        Button("Show in Finder") { NSWorkspace.shared.selectFile(nil, inFileViewerRootedAtPath: pair.local) }
        if let log = pair.logPath {
            Button("Open log") { NSWorkspace.shared.open(URL(fileURLWithPath: log)) }
        }
        if let service = pair.service {
            Divider()
            if service.canStop {
                Button("Stop watching until next login") { Task { await model.setService(of: pair, running: false) } }
            }
            if service.canStart {
                Button("Start watching") { Task { await model.setService(of: pair, running: true) } }
            }
        }
    }
}

private struct JobRow: View {
    let job: SyncJob
    @Environment(\.openWindow) private var openWindow

    var body: some View {
        HStack {
            VStack(alignment: .leading, spacing: 2) {
                Text(job.name).bold()
                Text(job.modeSummary).font(.caption).foregroundStyle(.secondary)
            }
            .help("\(job.left) → \(job.right)")
            Spacer()
            Button("Sync…") { openWindow.front(WindowID.sync, job.name) }
        }
    }
}

extension Condition {
    var symbol: String {
        switch self {
        case .ok: "checkmark.circle.fill"
        case .paused: "pause.circle"
        case .unknown: "questionmark.circle"
        case .attention: "exclamationmark.triangle.fill"
        }
    }

    var color: Color {
        switch self {
        case .ok: .green
        case .paused, .unknown: .secondary
        case .attention: .orange
        }
    }
}

extension SyncJob {
    var modeSummary: String {
        let left = (left as NSString).lastPathComponent, right = (right as NSString).lastPathComponent
        return switch mode {
        case "two-way": "\(left) ↔ \(right), both ways"
        case "update": "\(left) → \(right), newer files only"
        default: "\(left) → \(right), exact copy"
        }
    }
}
