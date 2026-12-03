import AppKit
import SwiftUI
import WebKit

// New sign-ins belong to the system browser. WebKit is used only to refresh
// or forget a connection explicitly made in an older version of AI Usage.
@MainActor
final class ClaudeBillingConnection: NSObject, ObservableObject, NSWindowDelegate {
    static let consoleURL = URL(string: "https://platform.claude.com/settings/billing")!
    private let orgKey = "ClaudeBilling.selectedOrganization"
    private let site: WKWebsiteDataStore
    private let defaults: UserDefaults
    private let cacheURL: URL
    private let read: (BillingResource, WKWebsiteDataStore) async throws -> Data
    private let changed: () -> Void
    private var operation: Task<Void, Never>?
    private var generation = 0
    private var window: NSWindow?
    @Published private(set) var selected: UUID?
    @Published private(set) var busy = false
    @Published private(set) var clearing = false
    @Published private(set) var message = ""

    init(site: WKWebsiteDataStore? = nil, defaults: UserDefaults = .standard, cacheURL: URL = BillingCache.url,
         read: @escaping (BillingResource, WKWebsiteDataStore) async throws -> Data = { try await $0.read(from: $1) }, changed: @escaping () -> Void) {
        self.site = site ?? .default(); self.defaults = defaults; self.cacheURL = cacheURL; self.read = read; self.changed = changed
        selected = defaults.string(forKey: orgKey).flatMap(UUID.init(uuidString:))
        super.init()
    }

    func show() {
        if window == nil {
            let w = NSWindow(contentRect: NSRect(x: 0, y: 0, width: 480, height: 220), styleMask: [.titled, .closable], backing: .buffered, defer: false)
            w.title = "Local Claude billing data"; w.isReleasedWhenClosed = false; w.delegate = self
            w.contentViewController = NSHostingController(rootView: BillingSettings(connection: self))
            w.center(); window = w
        }
        NSApp.activate(ignoringOtherApps: true); window?.makeKeyAndOrderFront(nil)
    }

    func windowWillClose(_ notification: Notification) { window = nil }

    func refresh() {
        guard let id = selected, !busy && !clearing else { return }
        generation += 1
        let ticket = generation
        busy = true; message = ""
        operation = Task {
            defer { if ticket == generation { busy = false; operation = nil } }
            do {
                let data = try await read(.credits(id), site)
                let group = try JSONDecoder().decode(BillingLedger.self, from: data).group()
                guard ticket == generation else { return }
                let now = Int64(Date().timeIntervalSince1970)
                try BillingCache(updated: now, attempted: now, failed: false, group: group).save(to: cacheURL)
                message = "Promotional credits refreshed."; changed()
            } catch {
                guard ticket == generation else { return }
                message = (error as? BillingProblem ?? (error is DecodingError ? .invalid : .offline)).rawValue
                if var cached = try? BillingCache.read(from: cacheURL) {
                    cached.failed = true; cached.attempted = Int64(Date().timeIntervalSince1970)
                    do { try cached.save(to: cacheURL); changed() } catch { message = BillingProblem.storage.rawValue }
                }
            }
        }
    }

    func disconnect() {
        guard !clearing else { return }
        generation += 1; operation?.cancel(); operation = nil; busy = false
        selected = nil; defaults.removeObject(forKey: orgKey)
        var removed = true
        do {
            if (try cacheURL.resourceValues(forKeys: [.isDirectoryKey])).isDirectory == true { throw BillingProblem.storage }
            try FileManager.default.removeItem(at: cacheURL)
        } catch let err as NSError where err.domain == NSCocoaErrorDomain && [NSFileNoSuchFileError, NSFileReadNoSuchFileError].contains(err.code) { }
        catch { removed = false }
        changed()
        clearing = true; message = "Clearing this app’s old Claude sign-in…"
        site.removeData(ofTypes: WKWebsiteDataStore.allWebsiteDataTypes(), modifiedSince: .distantPast) { [weak self] in
            self?.clearing = false; self?.message = removed ? "Local billing data cleared. Your browser sign-in was not changed." : "Disconnected and sign-in cleared. Could not delete the cached balance; retry Disconnect to remove it."
        }
    }
}

private struct BillingSettings: View {
    @ObservedObject var connection: ClaudeBillingConnection
    var body: some View {
        VStack(alignment: .leading, spacing: 12) {
            Text("Local Claude billing data").font(.title2.bold())
            Text("Billing opens in your default browser. AI Usage cannot read that sign-in. You can clear data left by an older in-app connection here.")
            if let selected = connection.selected {
                Text("Previously connected organization: \(selected.uuidString.lowercased())").textSelection(.enabled)
            }
            if !connection.message.isEmpty { Text(connection.message).font(.callout) }
            Button("Disconnect and forget local billing data") { connection.disconnect() }.disabled(connection.clearing)
        }.padding(18)
    }
}
