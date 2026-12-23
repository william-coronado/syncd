import SwiftUI
import SyncdKit

@MainActor
final class VerifyRun: ObservableObject {
    @Published private(set) var report: VerifyReport?
    @Published private(set) var error: String?
    let roots: PairRoots
    private let model: AppModel
    private var task: Task<Void, Never>?

    init(model: AppModel, roots: PairRoots) {
        self.model = model
        self.roots = roots
    }

    var isRunning: Bool { report == nil && error == nil }

    func begin() {
        guard task == nil else { return }
        task = Task {
            do {
                report = try await model.client().verify(left: roots.left, right: roots.right, stateDir: roots.stateDir)
            } catch is CancellationError {
                error = "Stopped."
            } catch {
                self.error = error.localizedDescription
            }
        }
    }

    func stop() { task?.cancel() }
}

/// A read-only comparison of both sides, by content.
struct VerifyView: View {
    @StateObject private var run: VerifyRun
    @Environment(\.dismiss) private var dismiss

    init(run: @autoclosure @escaping () -> VerifyRun) {
        _run = StateObject(wrappedValue: run())
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 10) {
            Text("\(run.roots.left) ↔ \(run.roots.right)").font(.caption).foregroundStyle(.secondary).textSelection(.enabled)
            if let report = run.report {
                Label(title(report), systemImage: report.status == "identical" ? "checkmark.circle.fill" : "exclamationmark.triangle.fill").font(.headline)
                Text("\(report.identical) of \(report.compared) files on both sides are identical.")
                PathList(title: "Only on this Mac", paths: report.onlyLeft)
                PathList(title: "Only on the share", paths: report.onlyRight)
                PathList(title: "Different content", paths: report.mismatched)
                PathList(title: "Could not be read", paths: report.unreadable.map(\.path))
                PathList(title: "Not compared: syncd never syncs links and special files", paths: report.skipped.map(\.path))
            } else if let error = run.error {
                Text(error).textSelection(.enabled)
            } else {
                ProgressView("Reading every file on both sides. Nothing is changed. This can take a while.")
                    .frame(maxWidth: .infinity, maxHeight: .infinity)
            }
            Spacer(minLength: 0)
            HStack {
                Spacer()
                if run.isRunning {
                    Button("Stop") { run.stop() }
                } else {
                    Button("Done") { dismiss() }.keyboardShortcut(.defaultAction)
                }
            }
        }
        .padding(16)
        .frame(minWidth: 460, minHeight: 300)
        .navigationTitle("Compare both sides")
        .onAppear { run.begin() }
        .onDisappear { run.stop() }
    }

    private func title(_ report: VerifyReport) -> String {
        switch report.status {
        case "identical": "Both sides are identical"
        case "different": "The two sides differ"
        default: "Some files could not be read"
        }
    }
}
