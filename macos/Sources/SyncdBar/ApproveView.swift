import SwiftUI
import SyncdKit

/// The deletions a daemon refused, for someone to approve or not.
struct ApproveView: View {
    @ObservedObject var model: AppModel
    let pairID: String
    @Environment(\.dismiss) private var dismiss

    var body: some View {
        VStack(alignment: .leading, spacing: 12) {
            if let pair = model.pairs.first(where: { $0.id == pairID }), let refusal = pair.refusedDeletes {
                Text("syncd stopped before deleting files in “\(pair.name)”").font(.headline)
                Text("It planned to delete \(refusal.deleteLocal) files on this Mac and \(refusal.deleteRemote) on the share, of \(refusal.tracked) it tracks. If you did not delete them yourself, one side may be missing files it should have: check both before approving.")
                    .fixedSize(horizontal: false, vertical: true)
                sample("On this Mac", refusal.sampleLocal, of: refusal.deleteLocal, note: "syncd keeps these in its trash, unless this folder is itself on a network share.")
                sample("On the share", refusal.sampleRemote, of: refusal.deleteRemote, note: "syncd keeps no copy of files deleted from a network share; the server may have its own recycle bin.")
                Spacer(minLength: 0)
                HStack {
                    Text("Refused \(refusal.time, format: .relative(presentation: .named))").font(.caption).foregroundStyle(.secondary)
                    Spacer()
                    Button("Not Now", role: .cancel) { dismiss() }.keyboardShortcut(.cancelAction)
                    Button("Approve and Delete", role: .destructive) {
                        // The refusal on screen, not whichever is current
                        // when syncd gets to it.
                        Task { await model.approve(refusal, for: pair) }
                        dismiss()
                    }
                    .disabled(model.busy.contains(pair.id))
                }
            } else {
                Text("There is nothing to approve any more.").frame(maxWidth: .infinity, maxHeight: .infinity)
            }
        }
        .padding(16)
        .frame(minWidth: 440, minHeight: 300)
    }

    @ViewBuilder private func sample(_ title: String, _ paths: [String]?, of total: Int, note: String) -> some View {
        if total > 0 {
            let shown = paths ?? []
            PathList(title: title, paths: shown, total: total)
            Text(shown.count < total ? "…and \(total - shown.count) more. \(note)" : note)
                .font(.caption).foregroundStyle(.secondary)
        }
    }
}
