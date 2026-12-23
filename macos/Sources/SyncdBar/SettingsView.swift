import AppKit
import ServiceManagement
import SwiftUI
import SyncdKit

@MainActor
final class SettingsState: ObservableObject {
    @Published var name = ""
    @Published var left = ""
    @Published var right = ""
    @Published var mode = "update"
    @Published var error: String?
    @Published private(set) var opensAtLogin = SMAppService.mainApp.status == .enabled

    var canAdd: Bool { ![name, left, right].contains { $0.trimmingCharacters(in: .whitespaces).isEmpty } }

    func add(to model: AppModel) async {
        do {
            try await model.add(SyncJob(name: name, left: left, right: right, mode: mode))
            (name, left, right, error) = ("", "", "", nil)
        } catch {
            self.error = error.localizedDescription
        }
    }

    func remove(_ job: SyncJob, from model: AppModel) async {
        do {
            try await model.removeJob(named: job.name)
            error = nil
        } catch {
            self.error = error.localizedDescription
        }
    }

    func setOpensAtLogin(_ on: Bool) {
        do {
            if on { try SMAppService.mainApp.register() } else { try SMAppService.mainApp.unregister() }
            error = nil
        } catch {
            self.error = error.localizedDescription
        }
        opensAtLogin = SMAppService.mainApp.status == .enabled
    }
}

struct SettingsView: View {
    @ObservedObject var model: AppModel
    @StateObject private var state = SettingsState()
    @AppStorage(SettingsKey.syncdPath) private var syncdPath = ""

    var body: some View {
        Form {
            Section("Jobs") {
                ForEach(model.jobs) { job in
                    HStack {
                        VStack(alignment: .leading) {
                            Text(job.name)
                            Text("\(job.left) → \(job.right) (\(job.mode))").font(.caption).foregroundStyle(.secondary)
                        }
                        Spacer()
                        Button("Remove") { Task { await state.remove(job, from: model) } }
                            .help("Removes the job only. No synced file is touched.")
                    }
                }
                TextField("New job name", text: $state.name, prompt: Text("photos"))
                FolderField(title: "Left folder", path: $state.left)
                FolderField(title: "Right folder", path: $state.right)
                Picker("Mode", selection: $state.mode) {
                    Text("Update: copy new and newer files to the right").tag("update")
                    Text("Mirror: make the right an exact copy, deleting extras").tag("mirror")
                    Text("Two-way: keep both sides the same").tag("two-way")
                }
                Button("Add Job") { Task { await state.add(to: model) } }.disabled(!state.canAdd)
            }
            Section("General") {
                Toggle("Open at login", isOn: Binding(get: { state.opensAtLogin }, set: { state.setOpensAtLogin($0) }))
                TextField("syncd command", text: $syncdPath, prompt: Text("Found automatically"))
                    .onSubmit { Task { await model.refresh() } }
                Text((try? model.client().executable.path).map { "Using \($0)" } ?? "syncd was not found")
                    .font(.caption).foregroundStyle(.secondary)
            }
            if let error = state.error {
                Text(error).foregroundStyle(.red).textSelection(.enabled)
            }
        }
        .formStyle(.grouped)
        .frame(width: 520, height: 520)
    }
}

private struct FolderField: View {
    let title: String
    @Binding var path: String

    var body: some View {
        HStack {
            TextField(title, text: $path, prompt: Text("/path/to/folder"))
            Button("Choose…") {
                let panel = NSOpenPanel()
                panel.canChooseDirectories = true
                panel.canChooseFiles = false
                panel.canCreateDirectories = true
                if panel.runModal() == .OK, let url = panel.url { path = url.path }
            }
        }
    }
}
