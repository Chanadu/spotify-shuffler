import AppIntents
import Security
import SwiftUI
import WebKit

let shuffleServer = URL(string: "https://web-pi.tail559d08.ts.net/spotify-shuffle/")!

private enum ShortcutError: LocalizedError {
    case storage, signIn, missing, busy, server

    var errorDescription: String? {
        switch self {
        case .storage: return "Unlock your iPhone and try accessing the Shuffle keychain again."
        case .signIn: return "Sign in to Shuffle and add this playlist again."
        case .missing: return "Open Shuffle and add this playlist to Shortcuts first."
        case .busy: return "Finish or resume your current shuffle before starting another."
        case .server: return "Shuffler could not confirm the request. Check the playlist in Shuffle."
        }
    }
}

// Keep credentials out of the App Entity, Siri metadata and shortcut exports.
private struct SavedPlaylist {
    let id: String
    let name: String
    let authorization: String

    private static var query: [String: Any] {
        [kSecClass as String: kSecClassGenericPassword,
         kSecAttrService as String: "com.chanadu.spotifyshuffler.playlists"]
    }

    static func choices() throws -> [ShufflePlaylist] {
        var request = query
        request[kSecReturnAttributes as String] = true
        request[kSecMatchLimit as String] = kSecMatchLimitAll
        var result: CFTypeRef?
        let status = SecItemCopyMatching(request as CFDictionary, &result)
        if status == errSecItemNotFound { return [] }
        guard status == errSecSuccess, let items = result as? [[String: Any]] else { throw ShortcutError.storage }
        return items.compactMap { item in
            guard let id = item[kSecAttrAccount as String] as? String,
                  let name = item[kSecAttrLabel as String] as? String else { return nil }
            return ShufflePlaylist(id: id, name: name)
        }
    }

    static func authorization(for id: String) throws -> String {
        var request = query
        request[kSecAttrAccount as String] = id
        request[kSecReturnData as String] = true
        var result: CFTypeRef?
        let status = SecItemCopyMatching(request as CFDictionary, &result)
        if status == errSecItemNotFound { throw ShortcutError.missing }
        guard status == errSecSuccess, let data = result as? Data,
              let token = String(data: data, encoding: .utf8) else { throw ShortcutError.storage }
        return token
    }

    func save() throws {
        var key = Self.query
        key[kSecAttrAccount as String] = id
        let values: [String: Any] = [
            kSecValueData as String: Data(authorization.utf8),
            kSecAttrLabel as String: name,
            kSecAttrAccessible as String: kSecAttrAccessibleWhenUnlockedThisDeviceOnly
        ]
        var status = SecItemUpdate(key as CFDictionary, values as CFDictionary)
        if status == errSecItemNotFound {
            status = SecItemAdd(key.merging(values) { _, new in new } as CFDictionary, nil)
        }
        guard status == errSecSuccess else { throw ShortcutError.storage }
    }

    static func remove(_ id: String) throws {
        var key = query
        key[kSecAttrAccount as String] = id
        let status = SecItemDelete(key as CFDictionary)
        guard status == errSecSuccess || status == errSecItemNotFound else { throw ShortcutError.storage }
    }

    static func post(_ path: String, id: String, header: String, value: String) async throws -> Data {
        var request = URLRequest(url: shuffleServer.appendingPathComponent(path), timeoutInterval: 15)
        request.httpShouldHandleCookies = false
        request.httpMethod = "POST"
        request.setValue(value, forHTTPHeaderField: header)
        request.setValue("application/json", forHTTPHeaderField: "Content-Type")
        request.setValue("respond-async", forHTTPHeaderField: "Prefer")
        request.httpBody = try JSONEncoder().encode(["playlist_id": id])
        let client = URLSession(configuration: .ephemeral, delegate: NoRedirects(), delegateQueue: nil)
        defer { client.finishTasksAndInvalidate() }
        let (data, response) = try await client.data(for: request)
        let status = (response as? HTTPURLResponse)?.statusCode
        if status == 401 || status == 403 { throw ShortcutError.signIn }
        if status == 409 { throw ShortcutError.busy }
        guard status == (path == "shuffle" ? 202 : 200) else { throw ShortcutError.server }
        return data
    }
}

struct ShufflePlaylist: AppEntity {
    static var typeDisplayRepresentation: TypeDisplayRepresentation = "Playlist"
    static var defaultQuery = PlaylistQuery()
    let id: String
    let name: String
    var displayRepresentation: DisplayRepresentation {
        DisplayRepresentation(title: "\(name)", subtitle: "Playlist • \(String(id.suffix(5)))")
    }
}

struct PlaylistQuery: EntityQuery {
    func entities(for identifiers: [String]) async throws -> [ShufflePlaylist] {
        let choices = try await suggestedEntities()
        return identifiers.compactMap { id in choices.first { $0.id == id } }
    }

    func suggestedEntities() async throws -> [ShufflePlaylist] {
        try SavedPlaylist.choices()
            .sorted { $0.name.localizedStandardCompare($1.name) == .orderedAscending }
    }
}

struct ShufflePlaylistIntent: AppIntent {
    static var title: LocalizedStringResource = "Shuffle Playlist"
    static var description = IntentDescription("Reorder the original Spotify playlist on the Shuffler server.")
    static var authenticationPolicy: IntentAuthenticationPolicy = .requiresAuthentication
    @Parameter(title: "Playlist") var playlist: ShufflePlaylist
    static var parameterSummary: some ParameterSummary {
        Summary("Shuffle \(\.$playlist)")
    }

    func perform() async throws -> some IntentResult & ProvidesDialog {
        let token = try SavedPlaylist.authorization(for: playlist.id)
        _ = try await SavedPlaylist.post("shuffle", id: playlist.id, header: "Authorization", value: token)
        return .result(dialog: "Started shuffling \(playlist.name).")
    }
}

struct ShuffleShortcuts: AppShortcutsProvider {
    static var appShortcuts: [AppShortcut] {
        AppShortcut(intent: ShufflePlaylistIntent(), phrases: [
            "Reorder \(\.$playlist) with \(\.applicationName)",
            "Reorder a playlist with \(\.applicationName)"
        ], shortTitle: "Shuffle Playlist", systemImageName: "shuffle")
    }
}

@MainActor
final class ShortcutSetup: NSObject, ObservableObject, WKScriptMessageHandler {
    @Published var selection: ShufflePlaylist?
    @Published var failure: String?
    @Published var saving = false
    @Published var saved = false
    private weak var webView: WKWebView?

    func install(in controller: WKUserContentController) {
        // Intercept only a real tap on the hosted picker. Browser users keep
        // the existing manual setup dialog, including on older Pi deployments.
        let script = """
        if (location.origin + location.pathname === "\(shuffleServer.absoluteString)") {
          document.addEventListener("click", event => {
            if (!event.isTrusted || !event.target.closest("#shortcut:not(:disabled)")) return;
            const selected = document.querySelector("#playlists input[name=playlist]:checked");
            if (!selected) return;
            event.preventDefault();
            event.stopImmediatePropagation();
            window.webkit.messageHandlers.savePlaylist.postMessage({
              id: selected.value,
              name: selected.closest(".playlist").querySelector(".playlist-name").textContent
            });
          }, true);
        }
        """
        controller.add(self, contentWorld: .defaultClient, name: "savePlaylist")
        controller.addUserScript(WKUserScript(source: script, injectionTime: .atDocumentEnd,
                                              forMainFrameOnly: true, in: .defaultClient))
    }

    func userContentController(_ userContentController: WKUserContentController, didReceive message: WKScriptMessage) {
        guard !saving, message.frameInfo.isMainFrame, let view = message.webView,
              let url = view.url, url.scheme == shuffleServer.scheme, url.host == shuffleServer.host,
              url.port == shuffleServer.port, url.path == shuffleServer.path,
              let body = message.body as? [String: String], let id = body["id"], let name = body["name"],
              id.range(of: "^[a-zA-Z0-9]{22}$", options: .regularExpression) != nil else { return }
        webView = view
        failure = nil
        saved = (try? SavedPlaylist.choices().contains { $0.id == id }) ?? false
        selection = ShufflePlaylist(id: id, name: name)
    }

    func save(_ playlist: ShufflePlaylist) async {
        guard !saving, let view = webView else { return }
        saving = true
        defer { saving = false }
        do {
            let cookies = await view.configuration.websiteDataStore.httpCookieStore.allCookies()
            guard let cookie = cookies.first(where: {
                $0.name == "shuffle_session" && $0.isSecure && $0.isHTTPOnly &&
                $0.domain == shuffleServer.host && $0.path == URLComponents(url: shuffleServer, resolvingAgainstBaseURL: false)?.path
            }) else { throw ShortcutError.signIn }
            let data = try await SavedPlaylist.post("api/shortcut", id: playlist.id, header: "Cookie",
                                                    value: "\(cookie.name)=\(cookie.value)")
            let payload = try JSONDecoder().decode([String: String].self, from: data)
            guard payload["playlist_id"] == playlist.id, let token = payload["authorization"],
                  token.range(of: "^Bearer ([0-9a-f]{64}[.])?[0-9a-f]{64}$", options: .regularExpression) != nil
            else { throw ShortcutError.server }
            try SavedPlaylist(id: playlist.id, name: playlist.name, authorization: token).save()
            ShuffleShortcuts.updateAppShortcutParameters()
            saved = true
            failure = nil
        } catch {
            failure = error.localizedDescription
        }
    }

    func remove(_ playlist: ShufflePlaylist) {
        do {
            try SavedPlaylist.remove(playlist.id)
            ShuffleShortcuts.updateAppShortcutParameters()
            selection = nil
        } catch {
            failure = error.localizedDescription
        }
    }
}

struct ShortcutSheet: View {
    @ObservedObject var setup: ShortcutSetup
    let playlist: ShufflePlaylist

    var body: some View {
        NavigationStack {
            List {
                Section {
                    Label(playlist.name, systemImage: "music.note.list").font(.headline)
                    Text("This action reorders the original playlist using Move. It stays available on this iPhone after you sign out.")
                }
                if setup.saved {
                    Section("Ready in Shortcuts") {
                        Text("For a Home Screen icon, create a shortcut with Shuffle Playlist, choose this playlist, then tap Details and Add to Home Screen.")
                        ShortcutsLink()
                    }
                }
                Section {
                    if let failure = setup.failure {
                        Text(failure).foregroundStyle(.red)
                    }
                    Button(setup.saved ? "Refresh shortcut access" : "Add to Shortcuts") {
                        Task { await setup.save(playlist) }
                    }
                    if setup.saved {
                        Button("Remove from Shortcuts", role: .destructive) { setup.remove(playlist) }
                    }
                    if setup.saving { ProgressView() }
                }
            }
            .navigationTitle("Shuffle Playlist")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .confirmationAction) {
                    Button("Done") { setup.selection = nil }
                }
            }
            .disabled(setup.saving)
            .interactiveDismissDisabled(setup.saving)
        }
    }
}
