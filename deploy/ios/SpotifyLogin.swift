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
    private weak var view: WKWebView?
    private let client = URLSession(configuration: .ephemeral, delegate: NoRedirects(), delegateQueue: nil)
    @Published var failure: String?
    private var pending = false

    func start(in webView: WKWebView) {
        guard !pending else { return }
        pending = true
        view = webView
        Task {
            defer { pending = false }
            do {
                let (data, response) = try await client.data(from: endpoint)
                if (response as? HTTPURLResponse)?.statusCode == 404 {
                    // Keep web sign-in available on older servers.
                    webView.load(URLRequest(url: serverURL.appendingPathComponent("auth/login")))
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

    func handle(_ url: URL) {
        guard url.scheme == callback.scheme, url.host == callback.host, url.path.isEmpty,
              url.user == nil, url.password == nil, url.port == nil else { return }
        _ = manager?.application(UIApplication.shared, open: url, options: [:])
    }

    func sessionManager(manager: SPTSessionManager, didFailWith error: Error) {
        guard manager === self.manager else { return }
        self.manager = nil
        failure = "Spotify sign-in did not finish. Tap Sign in with Spotify to try again."
    }

    func sessionManager(manager: SPTSessionManager, didInitiate session: SPTSession) {
        guard manager === self.manager, let webView = view else { return }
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
                guard let http = response as? HTTPURLResponse,
                      http.statusCode == 204,
                      let header = http.value(forHTTPHeaderField: "Set-Cookie"),
                      let cookie = HTTPCookie.cookies(withResponseHeaderFields: ["Set-Cookie": header],
                                                      for: endpoint).first,
                      cookie.name == "shuffle_session", cookie.isSecure, cookie.isHTTPOnly,
                      cookie.domain == serverURL.host else {
                    throw URLError(.badServerResponse)
                }
                await webView.configuration.websiteDataStore.httpCookieStore.setCookie(cookie)
                webView.load(URLRequest(url: serverURL))
            } catch {
                failure = "Spotify authorized the app, but Shuffler could not start a session. Try signing in again."
            }
        }
    }
}
