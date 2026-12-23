import Foundation

/// The trash of one folder, and restoring from it.
@MainActor
public final class RestoreModel: ObservableObject {
    /// A restore that found another file in its place. It names the version
    /// and folder it was about: what is selected may change before the answer.
    public struct Conflict: Equatable, Sendable {
        public var version: TrashVersion
        public var root: AppModel.TrashRoot
    }

    @Published public var root: AppModel.TrashRoot?
    @Published public var search = ""
    @Published public var selection: TrashVersion.ID?
    /// Folders chosen by hand, such as those of a job since removed.
    @Published public private(set) var chosen: [AppModel.TrashRoot] = []
    /// Asks whether to replace the file in `conflict`.
    @Published public var isConfirmingReplace = false
    @Published public private(set) var conflict: Conflict?
    @Published public private(set) var listing: TrashListing?
    @Published public private(set) var message: String?
    @Published public private(set) var isWorking = false

    private let client: @MainActor () throws -> SyncdClient

    public init(client: @escaping @MainActor () throws -> SyncdClient) {
        self.client = client
    }

    public var shown: [TrashVersion] {
        let versions = listing?.versions ?? []
        return search.isEmpty ? versions : versions.filter { $0.path.localizedCaseInsensitiveContains(search) }
    }

    public var selected: TrashVersion? { shown.first { $0.id == selection } }

    /// The folders to offer: the known ones, then those chosen by hand.
    public func roots(known: [AppModel.TrashRoot]) -> [AppModel.TrashRoot] {
        known + chosen.filter { !known.contains($0) }
    }

    public func choose(folder path: String, known: [AppModel.TrashRoot]) {
        let root = known.first { $0.path == path } ?? AppModel.TrashRoot(path: path)
        if !roots(known: known).contains(root) { chosen.append(root) }
        self.root = root
    }

    public func load() async {
        listing = nil
        selection = nil
        message = nil
        guard let root else { return }
        do {
            let found = try await client().trash(root: root.path, stateDir: root.stateDir)
            if root == self.root { listing = found } // not another root's, chosen meanwhile
        } catch {
            // Choosing another folder cancels this load; that is no error.
            if root == self.root, !Task.isCancelled { message = error.localizedDescription }
        }
    }

    /// Restores the selected version to where it was, or to `destination`.
    public func restoreSelected(to destination: String? = nil) async {
        guard let version = selected, let root else { return }
        await restore(Conflict(version: version, root: root), to: destination, replacing: false)
    }

    /// Restores the version that was in conflict, over the file in its place.
    public func replace(_ conflict: Conflict) async {
        await restore(conflict, to: nil, replacing: true)
    }

    private func restore(_ what: Conflict, to destination: String?, replacing: Bool) async {
        guard !isWorking else { return }
        isWorking = true
        defer { isWorking = false }
        do {
            let path = try await client().restore(what.version, root: what.root.path, stateDir: what.root.stateDir, to: destination, replacing: replacing)
            message = "Restored to \(path)"
        } catch {
            if destination == nil, !replacing, error.localizedDescription.contains("destination exists") {
                conflict = what
                isConfirmingReplace = true
            } else {
                message = error.localizedDescription
            }
        }
    }
}
