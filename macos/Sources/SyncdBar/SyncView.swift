import SwiftUI
import SyncdKit

/// One job's sync: scan, review, confirm, progress, result.
struct SyncView: View {
    @ObservedObject var session: SyncSession
    @StateObject private var ui = SyncViewState()
    @Environment(\.dismiss) private var dismiss

    var body: some View {
        VStack(alignment: .leading, spacing: 12) {
            content
            Spacer(minLength: 0)
            HStack {
                Spacer()
                buttons
            }
        }
        .padding(16)
        .frame(minWidth: 480, minHeight: 320)
        // Reopening the window of a sync that is still running shows it.
        .onAppear { session.begin() }
        .onDisappear {
            // A plan nobody can see must not hold the job's lock. A sync
            // already confirmed carries on.
            switch session.phase {
            case .scanning, .awaitingConfirmation: session.cancel()
            default: break
            }
        }
        .confirmationDialog(ui.question, isPresented: $ui.isAsking) {
            Button("Delete and Sync", role: .destructive) { session.confirm() }
            Button("Cancel", role: .cancel) {}
        } message: {
            Text("That is an unusually large part of the folder. If one side is missing files it should have, cancel and check it first.")
        }
    }

    @ViewBuilder private var content: some View {
        switch session.phase {
        case .idle, .scanning:
            ProgressView(session.stopRequested ? "Stopping…" : "Comparing both sides…")
                .frame(maxWidth: .infinity, maxHeight: .infinity)
        case .awaitingConfirmation(let plan):
            PlanHeader(plan: plan)
            ActionTable(actions: plan.actionsForReview)
        case .running(let plan, let progress):
            PlanHeader(plan: plan)
            if let progress {
                ProgressView(value: Double(progress.done), total: Double(max(progress.total, 1))) {
                    Text(session.stopRequested ? "Stopping…" : "\(progress.done) of \(progress.total) done")
                } currentValueLabel: {
                    Text("\(progress.bytes.formatted(.byteCount(style: .file))) copied")
                }
            } else {
                ProgressView(session.stopRequested ? "Stopping…" : "Syncing…")
            }
        case .finished(let report):
            ResultView(report: report, stopRequested: session.stopRequested)
        case .failed(let message):
            Label(session.stopRequested ? "Stopped" : "The sync could not run", systemImage: "exclamationmark.triangle.fill").font(.headline)
            Text(message).textSelection(.enabled)
        }
    }

    @ViewBuilder private var buttons: some View {
        switch session.phase {
        case .awaitingConfirmation(let plan):
            Button("Cancel", role: .cancel) {
                session.cancel()
                dismiss()
            }
            .keyboardShortcut(.cancelAction)
            Button("Sync") {
                let risk = DeletionRisk(plan)
                if risk.isLarge {
                    ui.ask(risk)
                } else {
                    session.confirm()
                }
            }
            .keyboardShortcut(.defaultAction)
        case .idle, .scanning, .running:
            Button("Stop") { session.cancel() }.disabled(session.stopRequested)
        case .finished, .failed:
            Button("Compare Again") { session.begin() }
            Button("Done") { dismiss() }.keyboardShortcut(.defaultAction)
        }
    }
}

@MainActor
private final class SyncViewState: ObservableObject {
    @Published var isAsking = false
    private(set) var question = ""

    func ask(_ risk: DeletionRisk) {
        question = "Delete \(risk.total) file\(risk.total == 1 ? "" : "s")?"
        isAsking = true
    }
}

private struct PlanHeader: View {
    let plan: JobReport

    var body: some View {
        let risk = DeletionRisk(plan)
        VStack(alignment: .leading, spacing: 4) {
            Text("\(plan.actions.count) change\(plan.actions.count == 1 ? "" : "s")").font(.headline)
            Text("Left: \(plan.left)").font(.caption).foregroundStyle(.secondary)
            Text("Right: \(plan.right)").font(.caption).foregroundStyle(.secondary)
            if risk.left > 0 {
                DeletionLine(count: risk.left, total: plan.files?.left, side: "left")
            }
            if risk.right > 0 {
                DeletionLine(count: risk.right, total: plan.files?.right, side: "right")
            }
            if !plan.unresolved.isEmpty {
                Label("\(plan.unresolved.count) changed on both sides at the same moment and will be left alone", systemImage: "questionmark.circle")
            }
        }
        .textSelection(.enabled)
    }
}

private struct DeletionLine: View {
    let count: Int
    let total: Int?
    let side: String

    var body: some View {
        Label("Deletes \(count)\(total.map { " of \($0)" } ?? "") file\(total ?? count == 1 ? "" : "s") on the \(side)", systemImage: "trash")
            .foregroundStyle(.red)
    }
}

private struct ActionTable: View {
    let actions: [PlanAction]

    var body: some View {
        Table(actions) {
            TableColumn("Change") { action in
                Text(action.label).foregroundStyle(action.isDeletion ? .red : .primary)
            }
            .width(min: 110, ideal: 150, max: 200)
            TableColumn("File") { action in
                Text(action.from.map { "\($0) → \(action.path)" } ?? action.path)
                    .lineLimit(1).truncationMode(.middle).help(action.path)
            }
        }
    }
}

private struct ResultView: View {
    let report: JobReport
    let stopRequested: Bool

    var body: some View {
        Label(title, systemImage: symbol).font(.headline)
        if report.status == "completed" || report.status == "unresolved" {
            Text("\(report.actions.count - report.deferred.count) of \(report.actions.count) changes made.")
        }
        if let error = report.error, !stopRequested || !report.failures.isEmpty {
            Text(error).textSelection(.enabled).lineLimit(6)
        }
        PathList(title: "Changed on both sides, left alone", paths: report.unresolved)
        PathList(title: "Failed", paths: report.failures.map { "\($0.path): \($0.error)" })
        PathList(title: "Skipped because the file changed meanwhile; sync again", paths: report.deferred.map(\.path))
    }

    private var title: String {
        if stopRequested { return report.status == "declined" ? "Cancelled; nothing was changed" : "Stopped" }
        return switch report.status {
        case "completed": "Sync complete"
        case "no_changes": "Already in sync"
        case "unresolved": "Done, with conflicts to resolve"
        case "declined": "Cancelled; nothing was changed"
        default: "The sync failed"
        }
    }

    private var symbol: String {
        switch report.status {
        case "completed", "no_changes": "checkmark.circle.fill"
        case "declined": "minus.circle"
        default: "exclamationmark.triangle.fill"
        }
    }
}

/// A titled list of paths; nothing when it is empty.
struct PathList: View {
    let title: String
    let paths: [String]
    /// How many there are, when paths is only a sample.
    var total: Int?

    var body: some View {
        if !paths.isEmpty {
            VStack(alignment: .leading, spacing: 4) {
                Text("\(title) (\(total ?? paths.count))").bold()
                List(Array(paths.enumerated()), id: \.offset) { _, path in
                    Text(path).textSelection(.enabled)
                }
                .frame(minHeight: 60)
            }
        }
    }
}

extension PlanAction {
    var label: String {
        switch action {
        case "copy_left_to_right": "Copy to right"
        case "copy_right_to_left": "Copy to left"
        case "delete_left": "Delete on left"
        case "delete_right": "Delete on right"
        case "move_left": "Move on left"
        case "move_right": "Move on right"
        case "conflict_left_wins": "Conflict: left is newer"
        case "conflict_right_wins": "Conflict: right is newer"
        default: action.replacingOccurrences(of: "_", with: " ")
        }
    }
}
