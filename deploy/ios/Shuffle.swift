import SwiftUI
import WebKit

@main
struct ShuffleApp: App {
    var body: some Scene {
        WindowGroup { RootView().preferredColorScheme(.dark) }
    }
}

private let petrol = UIColor(red: 16/255, green: 30/255, blue: 36/255, alpha: 1)
private let accent = Color(red: 1, green: 162/255, blue: 84/255)

struct RootView: View {
    @Environment(\.scenePhase) private var scenePhase
    @StateObject private var login = SpotifyLogin()
    @StateObject private var shortcuts = ShortcutSetup()
    @State private var error = ""

    var body: some View {
        ZStack {
            Color(uiColor: petrol).ignoresSafeArea()
            if error.isEmpty {
                PlaylistView(login: login, shortcuts: shortcuts, error: $error)
            } else {
                VStack {
                    Text(error).multilineTextAlignment(.center).padding()
                    Button("Retry") { error = "" }
                }
            }
        }.tint(accent)
        .sheet(item: $shortcuts.selection) { playlist in
            ShortcutSheet(setup: shortcuts, playlist: playlist)
        }
        .onChange(of: scenePhase) { phase in
            if phase == .active { login.checkReturn() }
        }
        .onOpenURL { login.handle($0) }
        .alert("Sign in with Spotify", isPresented: Binding(
            get: { login.failure != nil }, set: { if !$0 { login.failure = nil } }
        )) {
            Button("Use web sign-in") { login.webSignIn() }
            Button("Cancel", role: .cancel) {}
        } message: {
            Text(login.failure ?? "")
        }
    }
}

struct PlaylistView: UIViewRepresentable {
    let login: SpotifyLogin
    let shortcuts: ShortcutSetup
    @Binding var error: String

    func makeCoordinator() -> Coordinator { Coordinator(login: login, error: $error) }

    func makeUIView(context: Context) -> WKWebView {
        let configuration = WKWebViewConfiguration()
        shortcuts.install(in: configuration.userContentController)
        let view = WKWebView(frame: .zero, configuration: configuration)
        view.navigationDelegate = context.coordinator
        view.uiDelegate = context.coordinator
        view.isOpaque = false
        view.backgroundColor = petrol
        view.scrollView.contentInsetAdjustmentBehavior = .never
        view.allowsBackForwardNavigationGestures = true
        let refresh = UIRefreshControl()
        refresh.addTarget(context.coordinator, action: #selector(Coordinator.reload(_:)), for: .valueChanged)
        view.scrollView.alwaysBounceVertical = true
        view.scrollView.refreshControl = refresh
        context.coordinator.webView = view
        login.view = view
        view.load(URLRequest(url: login.serverURL))
        return view
    }

    func updateUIView(_ view: WKWebView, context: Context) {}

    final class Coordinator: NSObject, WKNavigationDelegate, WKUIDelegate {
        weak var webView: WKWebView?
        let error: Binding<String>
        let login: SpotifyLogin
        init(login: SpotifyLogin, error: Binding<String>) {
            self.login = login
            self.error = error
        }

        @objc func reload(_ sender: UIRefreshControl) {
            webView?.reload()
            sender.endRefreshing()
        }

        func webView(_ view: WKWebView, decidePolicyFor action: WKNavigationAction,
                     decisionHandler: @escaping (WKNavigationActionPolicy) -> Void) {
            guard let destination = action.request.url else { decisionHandler(.cancel); return }
            if action.navigationType == .linkActivated, action.sourceFrame.isMainFrame,
               action.targetFrame?.isMainFrame == true,
               action.sourceFrame.request.url?.host == login.serverURL.host,
               destination == login.serverURL.appendingPathComponent("auth/login") {
                decisionHandler(.cancel)
                login.start(in: view)
                return
            }
            let scheme = destination.scheme?.lowercased()
            if scheme == "spotify" || destination.host?.lowercased() == "open.spotify.com" {
                decisionHandler(.cancel)
                guard action.navigationType == .linkActivated else { return }
                let id = scheme == "spotify" ? String(destination.absoluteString.dropFirst("spotify:playlist:".count)) : destination.lastPathComponent
                guard id.range(of: "^[A-Za-z0-9]{22}$", options: .regularExpression) != nil,
                      let app = URL(string: "spotify:playlist:" + id),
                      let web = URL(string: "https://open.spotify.com/playlist/" + id) else { return }
                UIApplication.shared.open(app, options: [:]) { opened in
                    if !opened { UIApplication.shared.open(web) }
                }
                return
            }
            guard scheme == "https" || destination.absoluteString == "about:blank" else {
                decisionHandler(.cancel)
                return
            }
            if action.targetFrame == nil {
                decisionHandler(.cancel)
                view.load(action.request)
                return
            }
            decisionHandler(.allow)
        }

        func webView(_ view: WKWebView, didFailProvisionalNavigation navigation: WKNavigation!, withError failure: Error) {
            if (failure as NSError).code != NSURLErrorCancelled {
                error.wrappedValue = failure.localizedDescription
            }
        }

        func webViewWebContentProcessDidTerminate(_ view: WKWebView) { view.reload() }

        func webView(_ view: WKWebView, runJavaScriptConfirmPanelWithMessage message: String,
                     initiatedByFrame frame: WKFrameInfo, completionHandler: @escaping (Bool) -> Void) {
            guard let presenter = view.window?.rootViewController, presenter.presentedViewController == nil else {
                completionHandler(false)
                return
            }
            let alert = UIAlertController(title: frame.request.url?.host, message: message, preferredStyle: .alert)
            alert.addAction(UIAlertAction(title: "Cancel", style: .cancel) { _ in completionHandler(false) })
            alert.addAction(UIAlertAction(title: "Continue", style: .default) { _ in completionHandler(true) })
            presenter.present(alert, animated: true)
        }
    }
}
