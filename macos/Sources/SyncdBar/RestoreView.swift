import AppKit
import SwiftUI
import SyncdKit

@MainActor
final class RestoreState: ObservableObject {
    @Published var root: AppModel.TrashRoot?
    @Published var search = ""
    @Published var selection: TrashVersion.ID?
    @Published var isConfirmingReplace = false
    @Published private(set) var listing: TrashListing?
    @Published private(set) var message: String?
    @Published private(set) var isWorking = false

    var shown: [TrashVersion] {
        let versions = listing?.versions ?? []
        return search.isEmpty ? versions : versions.filter { $0.path.localizedCaseInsensitiveContains(search) }
    }

    var selected: TrashVersion? { shown.first { $0.id == selection } }

    func load(_ model: AppModel) async {
        listing = nil
        selection = nil
        message = nil
        guard let root else { return }
        do {
            let found = try await model.client().trash(root: root.path, stateDir: root.stateDir)
            if root == self.root { listing = found } // not another root's, chosen meanwhile
        } catch {
            // Choosing another folder cancels this load; that is no error.
            if root == self.root, !Task.isCancelled { message = error.localizedDescription }
        }
    }

    func restore(_ version: TrashVersion, _ model: AppModel, to destination: String? = nil, replacing: Bool = false) async {
        guard let root else { return }
        isWorking = true
        defer { isWorking = false }
        do {
            let path = try await model.client().restore(version, root: root.path, stateDir: root.stateDir, to: destination, replacing: replacing)
            message = "Restored to \(path)"
        } catch {
            if destination == nil, !replacing, error.localizedDescription.contains("destination exists") {
                isConfirmingReplace = true
            } else {
                message = error.localizedDescription
            }
        }
    }
}

/// Files syncd deleted and kept, and a way to get them back.
struct RestoreView: View {
    @ObservedObject var model: AppModel
    @StateObject private var state = RestoreState()

    var body: some View {
        VStack(alignment: .leading, spacing: 10) {
            HStack {
                Picker("Folder", selection: $state.root) {
                    ForEach(model.trashRoots) { Text($0.path).tag(Optional($0)) }
                }
                TextField("Search", text: $state.search).frame(maxWidth: 180)
            }
            Table(state.shown, selection: $state.selection) {
                TableColumn("File") { Text($0.path).lineLimit(1).truncationMode(.middle).help($0.path) }
                TableColumn("Deleted") { Text([$0.day, $0.time].compactMap(\.self).joined(separator: " ")) }.width(ideal: 110, max: 150)
                TableColumn("Size") { Text($0.size.formatted(.byteCount(style: .file))) }.width(ideal: 70, max: 100)
            }
            .overlay {
                if state.listing?.versions.isEmpty == true { Text("No deleted files are kept for this folder.").foregroundStyle(.secondary) }
            }
            if let note = state.listing?.networkNote, !note.isEmpty {
                Text(note).font(.caption).foregroundStyle(.secondary)
            }
            HStack {
                if let message = state.message { Text(message).font(.callout).textSelection(.enabled).lineLimit(3) }
                Spacer()
                Button("Restore As…") {
                    guard let version = state.selected, let path = chooseDestination(for: version) else { return }
                    Task { await state.restore(version, model, to: path) }
                }
                Button("Restore") {
                    guard let version = state.selected else { return }
                    Task { await state.restore(version, model) }
                }
                .keyboardShortcut(.defaultAction)
            }
            .disabled(state.selected == nil || state.isWorking)
        }
        .padding(16)
        .frame(minWidth: 560, minHeight: 320)
        .onAppear { if state.root == nil { state.root = model.trashRoots.first } }
        .task(id: state.root) { await state.load(model) }
        .confirmationDialog("A file with this name is there now. Replace it?", isPresented: $state.isConfirmingReplace) {
            Button("Replace", role: .destructive) {
                guard let version = state.selected else { return }
                Task { await state.restore(version, model, replacing: true) }
            }
            Button("Cancel", role: .cancel) {}
        } message: {
            Text("syncd keeps the current file in its trash first.")
        }
    }

    private func chooseDestination(for version: TrashVersion) -> String? {
        let panel = NSSavePanel()
        panel.nameFieldStringValue = (version.path as NSString).lastPathComponent
        panel.message = "Choose a new name or place. An existing file is not replaced."
        return panel.runModal() == .OK ? panel.url?.path : nil
    }
}
