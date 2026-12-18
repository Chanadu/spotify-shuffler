import SpotifyiOS
import SwiftUI
import WebKit

private final class NoRedirects: NSObject, URLSessionTaskDelegate {
    func urlSession(_ session: URLSession, task: URLSessionTask,
                    willPerformHTTPRedirection response: HTTPURLResponse, newRequest request: URLRequest,
                    completionHandler: @escaping (URLRequest?) -> Void) {
        completionHandler(nil)
    }
}

@MainActor
final class SpotifyLogin: NSObject, ObservableObject, SPTSessionManagerDelegate {
    let serverURL = URL(string: "https://web-pi.tail559d08.ts.net/spotify-shuffle/")!
    private let callback = URL(string: "com.chanadu.spotifyshuffler://spotify-login-callback")!
    private var endpoint: URL { serverURL.appendingPathComponent("auth/ios") }
    private var manager: SPTSessionManager?
    weak var view: WKWebView?
    private var receivedCallback = false
    private var returnCheck: Task<Void, Never>?
    private let client = URLSession(configuration: .ephemeral, delegate: NoRedirects(), delegateQueue: nil)
    @Published var failure: String?
    private var pending = false

    func webSignIn() {
        manager = nil
        returnCheck?.cancel()
        view?.load(URLRequest(url: serverURL.appendingPathComponent("auth/login")))
    }

    func start(in webView: WKWebView) {
        guard !pending else { return }
        returnCheck?.cancel()
        manager = nil
        receivedCallback = false
        pending = true
        view = webView
        Task {
            defer { pending = false }
            do {
                let (data, response) = try await client.data(from: endpoint)
                if (response as? HTTPURLResponse)?.statusCode == 404 {
                    // Keep web sign-in available on older servers.
                    webSignIn()
                    return
                }
                guard (response as? HTTPURLResponse)?.statusCode == 200,
                      let id = try JSONDecoder().decode([String: String].self, from: data)["client_id"],
                      !id.isEmpty else { throw URLError(.badServerResponse) }
                let configuration = SPTConfiguration(clientID: id, redirectURL: callback)
                let login = SPTSessionManager(configuration: configuration, delegate: self)
                manager = login
                let scopes: SPTScope = [.playlistReadPrivate, .playlistReadCollaborative,
                                        .playlistModifyPrivate, .playlistModifyPublic]
                login.initiateSession(with: scopes, options: .default, campaign: nil)
            } catch {
                failure = "Could not reach Shuffler. Check your connection and try again."
            }
        }
    }

    // iOS can activate the scene before delivering the URL. Allow time for
    // both the callback and the SDK's asynchronous PKCE exchange.
    func checkReturn() {
        guard let login = manager else { return }
        returnCheck?.cancel()
        returnCheck = Task { [weak self, weak login] in
            try? await Task.sleep(nanoseconds: 15_000_000_000)
            guard !Task.isCancelled, let self, let login, self.manager === login else { return }
            self.manager = nil
            self.failure = self.receivedCallback
                ? "Spotify returned, but the SDK did not finish authorization."
                : "Shuffle reopened without a Spotify callback. Check the redirect URI and iOS bundle ID in Spotify settings. Installed ID: " + (Bundle.main.bundleIdentifier ?? "unknown")
        }
    }

    func handle(_ url: URL) {
        guard let login = manager else {
            failure = "No sign-in was in progress. Start sign-in again from Shuffle."
            return
        }
        guard url.scheme?.lowercased() == callback.scheme, url.host?.lowercased() == callback.host,
              url.path.isEmpty || url.path == "/", url.user == nil, url.password == nil,
              url.port == nil else {
            manager = nil
            failure = "The Spotify callback did not match the registered Shuffle address."
            return
        }
        receivedCallback = true
        checkReturn()
        // Never display the raw callback, which can include an authorization code.
        let accepted = login.application(UIApplication.shared, open: url, options: [:])
        if !accepted, manager === login {
            manager = nil
            failure = "The Spotify SDK could not read the sign-in callback."
        }
    }

    func sessionManager(manager: SPTSessionManager, didFailWith error: Error) {
        guard manager === self.manager else { return }
        self.manager = nil
        let code = (error as NSError).code
        let bundle = Bundle.main.bundleIdentifier ?? "unknown"
        failure = "Spotify sign-in failed (SDK error \(code)). Check the iOS bundle ID in Spotify settings. Installed ID: \(bundle)"
    }

    func sessionManager(manager: SPTSessionManager, didInitiate session: SPTSession) {
        guard manager === self.manager else { return }
        guard let webView = view else {
            self.manager = nil
            failure = "The Shuffle page closed during sign-in. Reload and try again."
            return
        }
        self.manager = nil
        pending = true
        Task {
            defer { pending = false }
            do {
                var request = URLRequest(url: endpoint)
                request.httpMethod = "POST"
                request.httpShouldHandleCookies = false
                request.setValue("application/json", forHTTPHeaderField: "Content-Type")
                request.setValue("ios", forHTTPHeaderField: "X-Shuffle-Client")
                request.httpBody = try JSONEncoder().encode(["refresh_token": session.refreshToken])
                let (_, response) = try await client.data(for: request)
                guard let http = response as? HTTPURLResponse else { throw URLError(.badServerResponse) }
                guard http.statusCode == 204 else {
                    failure = "The Shuffler server could not verify the Spotify login (HTTP \(http.statusCode))."
                    return
                }
                guard let header = http.value(forHTTPHeaderField: "Set-Cookie"),
                      let cookie = HTTPCookie.cookies(withResponseHeaderFields: ["Set-Cookie": header],
                                                      for: endpoint).first,
                      cookie.name == "shuffle_session", cookie.isSecure, cookie.isHTTPOnly,
                      cookie.domain == serverURL.host else {
                    failure = "The server did not return a valid Shuffle session cookie."
                    return
                }
                let store = webView.configuration.websiteDataStore.httpCookieStore
                await store.setCookie(cookie)
                let saved = await store.allCookies()
                guard saved.contains(where: { $0.name == cookie.name && $0.value == cookie.value && $0.domain == cookie.domain }) else {
                    failure = "The web view could not save your Shuffle session."
                    return
                }
                webView.load(URLRequest(url: serverURL, cachePolicy: .reloadIgnoringLocalCacheData))
            } catch {
                failure = "Spotify authorized the app, but Shuffler could not start a session. Try signing in again."
            }
        }
    }
}
