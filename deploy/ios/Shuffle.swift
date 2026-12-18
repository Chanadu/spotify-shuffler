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
    @AppStorage("serverURL") private var server = ""
    @State private var draft = ""
    @State private var error = ""
    @State private var reload = UUID()

    var body: some View {
        ZStack {
            Color(uiColor: petrol).ignoresSafeArea()
            if !server.isEmpty, let url = URL(string: server) {
                VStack(spacing: 0) {
                    HStack {
                        Button("Server") { draft = server; server = ""; error = "" }
                        Spacer()
                        Text(url.host ?? "").font(.caption).lineLimit(1).foregroundColor(.secondary)
                        Spacer()
                        Button { error = ""; reload = UUID() } label: {
                            Image(systemName: "arrow.clockwise").frame(width: 44, height: 44)
                        }.accessibilityLabel("Reload")
                    }.padding(.horizontal)
                    if error.isEmpty {
                        PlaylistView(url: url, error: $error).id(reload)
                    } else {
                        Spacer()
                        Text(error).multilineTextAlignment(.center).padding()
                        Button("Retry") { error = ""; reload = UUID() }
                        Spacer()
                    }
                }
            } else {
                VStack(alignment: .leading, spacing: 18) {
                    Image(systemName: "shuffle").font(.largeTitle).foregroundColor(accent)
                    Text("Connect to Shuffle").font(.largeTitle.bold())
                    Text("Enter the HTTPS address of your Shuffler server, including its path.").foregroundColor(.secondary)
                    TextField("https://example.com/spotify-shuffle/", text: $draft)
                        .keyboardType(.URL).textContentType(.URL).textInputAutocapitalization(.never)
                        .autocorrectionDisabled().textFieldStyle(.roundedBorder)
                    if !error.isEmpty { Text(error).foregroundColor(.red) }
                    Button(action: connect) {
                        Text("Connect").bold().frame(maxWidth: .infinity).padding(.vertical, 6)
                    }.buttonStyle(.borderedProminent).foregroundColor(.black)
                }.padding(24).frame(maxWidth: 480)
            }
        }.tint(accent)
    }

    func connect() {
        let address = draft.trimmingCharacters(in: .whitespacesAndNewlines)
        guard let url = URL(string: address), url.scheme?.lowercased() == "https",
              let host = url.host, !host.isEmpty, url.user == nil, url.password == nil,
              url.query == nil, url.fragment == nil else {
            error = "Use an HTTPS address without credentials, a query or a fragment."
            return
        }
        error = ""
        server = address.hasSuffix("/") ? address : address + "/"
    }
}

struct PlaylistView: UIViewRepresentable {
    let url: URL
    @Binding var error: String

    func makeCoordinator() -> Coordinator { Coordinator(error: $error) }

    func makeUIView(context: Context) -> WKWebView {
        let view = WKWebView()
        view.navigationDelegate = context.coordinator
        view.uiDelegate = context.coordinator
        view.isOpaque = false
        view.backgroundColor = petrol
        view.scrollView.contentInsetAdjustmentBehavior = .never
        view.allowsBackForwardNavigationGestures = true
        view.load(URLRequest(url: url))
        return view
    }

    func updateUIView(_ view: WKWebView, context: Context) {}

    final class Coordinator: NSObject, WKNavigationDelegate, WKUIDelegate {
        let error: Binding<String>
        init(error: Binding<String>) { self.error = error }

        func webView(_ view: WKWebView, decidePolicyFor action: WKNavigationAction,
                     decisionHandler: @escaping (WKNavigationActionPolicy) -> Void) {
            guard let destination = action.request.url else { decisionHandler(.cancel); return }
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
