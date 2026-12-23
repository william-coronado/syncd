import AppKit
import SwiftUI
import SyncdKit

/// Files syncd deleted and kept, and a way to get them back.
struct RestoreView: View {
    @ObservedObject var model: AppModel
    @StateObject private var state: RestoreModel

    init(model: AppModel) {
        self.model = model
        _state = StateObject(wrappedValue: RestoreModel(client: { try model.client() }))
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 10) {
            HStack {
                Picker("Folder", selection: $state.root) {
                    ForEach(state.roots(known: model.trashRoots)) { Text($0.path).tag(Optional($0)) }
                }
                Button("Other Folder…") {
                    if let path = chooseFolder() { state.choose(folder: path, known: model.trashRoots) }
                }
                .help("A folder that is no longer watched or in a job")
                TextField("Search", text: $state.search).frame(maxWidth: 180)
            }
            Table(state.shown, selection: $state.selection) {
                TableColumn("File") { Text($0.path).lineLimit(1).truncationMode(.middle).help($0.path) }
                TableColumn("Deleted") { Text([$0.day, $0.time].compactMap(\.self).joined(separator: " ")) }.width(ideal: 110, max: 150)
                TableColumn("Size") { Text($0.size.formatted(.byteCount(style: .file))) }.width(ideal: 70, max: 100)
            }
            .overlay {
                if state.listing?.versions.isEmpty == true {
                    Text(state.emptyNote).foregroundStyle(.secondary).multilineTextAlignment(.center).textSelection(.enabled).padding()
                }
            }
            if let note = state.listing?.networkNote, !note.isEmpty {
                Text(note).font(.caption).foregroundStyle(.secondary)
            }
            HStack {
                if let message = state.message { Text(message).font(.callout).textSelection(.enabled).lineLimit(3) }
                Spacer()
                Button("Restore As…") {
                    guard let version = state.selected, let path = chooseDestination(for: version) else { return }
                    Task { await state.restoreSelected(to: path) }
                }
                Button("Restore") {
                    Task { await state.restoreSelected() }
                }
                .keyboardShortcut(.defaultAction)
            }
            .disabled(state.selected == nil || state.isWorking)
        }
        .padding(16)
        .frame(minWidth: 560, minHeight: 320)
        .onAppear { if state.root == nil { state.root = model.trashRoots.first } }
        .task(id: state.root) { await state.load() }
        .confirmationDialog("A file with this name is there now. Replace it?", isPresented: $state.isConfirmingReplace, presenting: state.conflict) { conflict in
            Button("Replace", role: .destructive) { Task { await state.replace(conflict) } }
            Button("Cancel", role: .cancel) {}
        } message: { conflict in
            Text("\(conflict.version.path)\nsyncd keeps the current file in its trash first.")
        }
    }

    private func chooseFolder() -> String? {
        let panel = NSOpenPanel()
        panel.canChooseDirectories = true
        panel.canChooseFiles = false
        panel.message = "Choose the folder syncd deleted files from."
        return panel.runModal() == .OK ? panel.url?.path : nil
    }

    private func chooseDestination(for version: TrashVersion) -> String? {
        let panel = NSSavePanel()
        panel.nameFieldStringValue = (version.path as NSString).lastPathComponent
        panel.message = "Choose a new name or place. An existing file is not replaced."
        return panel.runModal() == .OK ? panel.url?.path : nil
    }
}
