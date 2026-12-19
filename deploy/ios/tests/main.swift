import Foundation

let base = URL(string: "https://pi.example/spotify-shuffle/")!
let path = base.absoluteString + "shuffle/status/TEST123"
func job(_ url: String) throws -> ShortcutJob {
    let data = try JSONEncoder().encode(["status_url": url])
    return try ShortcutJob(accepted: data, playlistID: "test", server: base)
}
let accepted = try job(path)
let request = accepted.request(server: base, token: "Bearer example")
precondition(request.url?.absoluteString == path)
precondition(request.httpMethod == "GET" && request.httpBody == nil)
precondition(request.value(forHTTPHeaderField: "Authorization") == "Bearer example")
for url in ["https://other.example/shuffle/status/TEST123", path + "/cancel", path + "?extra", path + "%2F"] {
    precondition((try? job(url)) == nil)
}
let bar = Progress(totalUnitCount: -1)
func status(_ json: String) throws -> ShuffleStatus {
    let update = try JSONDecoder().decode(ShuffleStatus.self, from: Data(json.utf8))
    update.report(to: bar)
    return update
}
let preparing = try status(#"{"stage":"reading","loaded":0}"#)
precondition(!preparing.terminal)
let partial = try status(#"{"stage":"reordering","loaded":13,"total":52}"#)
precondition(!partial.terminal && partial.message.contains("25%") && bar.fractionCompleted == 0.25)
let done = try status(#"{"stage":"done","loaded":52,"total":52}"#)
precondition(done.terminal && bar.isFinished)
let canceled = try status(#"{"stage":"canceled","loaded":0}"#)
precondition(canceled.terminal && canceled.message.contains("canceled"))
let failure = try status(#"{"stage":"error","loaded":0,"error":"No access"}"#)
precondition(failure.terminal && failure.message == "No access")
print("Shortcut status checks passed")
