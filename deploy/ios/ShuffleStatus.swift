import Foundation

struct ShortcutJob: Codable {
    let playlistID: String
    private let jobID: String
    private static let storageKey = "lastShortcutJob"

    init(accepted data: Data, playlistID: String, server: URL) throws {
        struct Acceptance: Decodable { let status_url: String }
        let reply = try JSONDecoder().decode(Acceptance.self, from: data)
        let prefix = server.appendingPathComponent("shuffle/status").absoluteString + "/"
        guard reply.status_url.hasPrefix(prefix) else { throw URLError(.badServerResponse) }
        self.playlistID = playlistID
        self.jobID = String(reply.status_url.dropFirst(prefix.count))
        guard validID else { throw URLError(.badServerResponse) }
    }

    private var validID: Bool {
        !jobID.isEmpty && jobID.utf8.count <= 128 &&
            jobID.utf8.allSatisfy { (48...57).contains($0) || (65...90).contains($0) || (97...122).contains($0) }
    }

    func save() throws {
        // Only opaque IDs go to defaults. The playlist key stays in Keychain.
        UserDefaults.standard.set(try JSONEncoder().encode(self), forKey: Self.storageKey)
    }

    static var latest: Self? {
        guard let data = UserDefaults.standard.data(forKey: storageKey),
              let job = try? JSONDecoder().decode(Self.self, from: data), job.validID else { return nil }
        return job
    }

    func request(server: URL, token: String) -> URLRequest {
        let url = server.appendingPathComponent("shuffle/status").appendingPathComponent(jobID)
        var request = URLRequest(url: url, cachePolicy: .reloadIgnoringLocalCacheData, timeoutInterval: 4)
        request.httpShouldHandleCookies = false
        request.setValue(token, forHTTPHeaderField: "Authorization")
        return request
    }
}

struct ShuffleStatus: Decodable {
    enum Stage: String, Decodable { case reading, reordering, done, canceled, error }
    let stage: Stage
    let loaded: Int
    let total: Int?
    let error: String?

    var terminal: Bool {
        switch stage {
        case .done, .error, .canceled: return true
        case .reading, .reordering: return false
        }
    }

    var message: String {
        switch stage {
        case .reading: return "Preparing playlist…"
        case .reordering:
            guard let total, total > 0 else { return "Reordering tracks…" }
            let count = min(max(0, loaded), total)
            return "\(count) of \(total) tracks (\(Int(Double(count) / Double(total) * 100))%)."
        case .done: return "Shuffle complete. \(loaded) tracks."
        case .canceled: return "Shuffle canceled. Any saved moves remain in the playlist."
        case .error: return error ?? "Spotify couldn’t finish the shuffle."
        }
    }

    func report(to progress: Progress?) {
        guard let progress else { return }
        progress.localizedDescription = message
        if let total, total > 0 {
            progress.totalUnitCount = Int64(total)
            progress.completedUnitCount = Int64(stage == .done ? total : min(max(0, loaded), total))
        }
    }
}
