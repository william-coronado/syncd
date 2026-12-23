import SwiftUI
import SyncdKit

// The Command Line Tools ship no plugin for SwiftUI's own macros, so this
// target must do without @State and #Preview (in the macOS 27 SDK both are
// macros). View state lives in ObservableObjects instead.

@main
struct SyncdBarApp: App {
    @NSApplicationDelegateAdaptor(AppDelegate.self) private var delegate
    @StateObject private var model = AppDelegate.model

    var body: some Scene {
        MenuBarExtra {
            PanelView(model: model)
        } label: {
            Image(systemName: model.icon.symbol)
                .accessibilityLabel("syncd: \(model.icon.label)")
        }
        .menuBarExtraStyle(.window)

        WindowGroup("Sync", id: WindowID.sync, for: String.self) { $job in
            if let job {
                SyncView(session: model.session(for: job))
                    .navigationTitle("Sync “\(job)”")
            }
        }
        .windowResizability(.contentMinSize)
        .defaultSize(width: 620, height: 480)
        .restorationBehavior(.disabled)

        WindowGroup("Refused deletions", id: WindowID.approve, for: String.self) { $pair in
            if let pair { ApproveView(model: model, pairID: pair) }
        }
        .defaultSize(width: 520, height: 420)
        .restorationBehavior(.disabled)

        WindowGroup("Compare", id: WindowID.verify, for: PairRoots.self) { $roots in
            if let roots { VerifyView(run: VerifyRun(model: model, roots: roots)) }
        }
        .defaultSize(width: 560, height: 420)
        .restorationBehavior(.disabled)

        Window("Restore deleted files", id: WindowID.restore) {
            RestoreView(model: model)
        }
        .defaultSize(width: 680, height: 460)
        .restorationBehavior(.disabled)

        Settings { SettingsView(model: model) }
    }
}

enum WindowID {
    static let sync = "sync", approve = "approve", verify = "verify", restore = "restore"
}

/// The two folders a comparison window is for.
struct PairRoots: Codable, Hashable {
    var left: String
    var right: String
    var stateDir: String?
}

@MainActor
final class AppDelegate: NSObject, NSApplicationDelegate {
    static let model = AppModel(
        makeClient: {
            SyncdLocator.find(preferred: UserDefaults.standard.string(forKey: SettingsKey.syncdPath) ?? "")
                .map(SyncdClient.init(executable:))
        },
        notify: { Notifier.shared.post($0) }
    )

    func applicationDidFinishLaunching(_ notification: Notification) {
        Notifier.shared.start()
        Self.model.startPolling()
    }

    // Closing the last window leaves the menu bar item running.
    func applicationShouldTerminateAfterLastWindowClosed(_ sender: NSApplication) -> Bool { false }
}

enum SettingsKey {
    static let syncdPath = "syncdPath"
}

extension AppModel.Icon {
    var symbol: String {
        switch self {
        case .idle: "arrow.triangle.2.circlepath"
        case .ok: "checkmark.circle"
        case .syncing: "arrow.triangle.2.circlepath.circle.fill"
        case .attention: "exclamationmark.triangle.fill"
        }
    }

    var label: String {
        switch self {
        case .idle: "nothing watched"
        case .ok: "in sync"
        case .syncing: "syncing"
        case .attention: "needs attention"
        }
    }
}

extension OpenWindowAction {
    /// Opens a window in front: a menu bar app is not the active app.
    @MainActor func front(_ id: String) {
        self(id: id)
        NSApp.activate(ignoringOtherApps: true)
    }

    @MainActor func front<Value: Codable & Hashable>(_ id: String, _ value: Value) {
        self(id: id, value: value)
        NSApp.activate(ignoringOtherApps: true)
    }
}
