import AVFoundation
import Foundation
import SiloDirect

/// What the example needs to reach a server. In a real app these come from the sign-in; here the build writes them into
/// Info.plist (ExampleBaseURL, ExampleToken, ExampleProfile, ExampleItem and, for a second play as HLS, ExampleHLSItem), so
/// there is no login, browse or settings screen.
struct ExampleConfig {
    let baseURL: URL
    /// The bearer token of a signed-in session: Silo refuses to enroll an API key.
    let token: String
    /// The household profile that watches (GET /api/v2/profiles lists them).
    let profileID: String
    /// An item with an H.264 and AAC MP4 file, which this player claims to play as it is.
    let itemID: String
    /// An item the server has to repackage for this player, such as an H.264 and AAC MKV: its plan is HLS. Optional.
    let hlsItemID: String?

    static func fromBundle() -> ExampleConfig? {
        func value(_ key: String) -> String? { Bundle.main.object(forInfoDictionaryKey: key) as? String }
        guard let base = value("ExampleBaseURL").flatMap(URL.init(string:)), let token = value("ExampleToken"),
              let profile = value("ExampleProfile"), let item = value("ExampleItem")
        else { return nil }
        return ExampleConfig(baseURL: base, token: token, profileID: profile, itemID: item, hlsItemID: value("ExampleHLSItem"))
    }
}

/// What the run saw, written to Documents/example-result.json for the CI job to read.
struct ExampleResult: Codable {
    var transport = ""
    var executor = ""
    /// Whether the stream URL is a loopback gateway URL. The URL holds a token (contract v2: never log a gateway URL).
    var streamIsLoopback = false
    var streamProtocol = ""
    var playedSeconds = 0.0
    /// The same for the HLS plan: its executor and the seconds it played.
    var hlsExecutor = ""
    var hlsPlayedSeconds = 0.0
    var externalPlaybackAllowed = true
    /// The protocol URLSession negotiated against the server's regular origin, which advertises `Alt-Svc: h3`.
    var regularOriginProtocol = ""
    var actionsSeen: [String] = []
    var error = ""
}

/// The integration example: it walks contract v2 in order against a Silo server, and plays the result with AVPlayer.
///
/// The numbered steps are the order the contract tells an app to follow. The app keeps its own sign-in, HTTP stack and
/// player; the bundle sees only the capability document, the enrollment answers and the playback plan.
@MainActor
final class Integration {
    private let config: ExampleConfig
    private let http = URLSession(configuration: .ephemeral)
    private(set) var player: AVPlayer?
    private var result = ExampleResult()
    // The loaders outlive the players that use them: an asset holds its resource loader's delegate weakly.
    private var loaders: [HeaderLoader] = []

    init(config: ExampleConfig) { self.config = config }

    func run() async -> ExampleResult {
        do {
            try await walk()
        } catch {
            result.error = "\(error)"
        }
        return result
    }

    private func walk() async throws {
        // 1. Create one client per server and account. The storage key names both and holds no secret: the node key is
        //    stored under it, so the same name finds the same key on the next launch. It is made of the server's ID and the
        //    account's ID, never of an address: every address of one server gives one key, and two accounts give two.
        let key = try await storageKey()
        let client = try await SiloDirectClient(baseURL: config.baseURL, deviceID: "example-device", storageKey: key)
        do {
            try await playOnce(client)
            if let hlsItemID = config.hlsItemID { try await playHLS(client, hlsItemID) }
        } catch {
            await client.close()
            throw error
        }
        // 10. Sign-out order: withdraw with the server first (the app's own call), then close the client, then discard the
        //     app's credentials. The client keeps the node key for this server and account.
        await client.close()
    }

    private func playOnce(_ client: SiloDirectClient) async throws {
        // 2. Fetch the capability document and give it to the client as it is. Tell the client the device's connection
        //    path (the app's own setting; automatic here).
        try await client.setCapability(String(decoding: try await get("/api/v2/capabilities/direct-connections"), as: UTF8.self))
        await client.setConnectionPath(.automatic)

        // 3. Say what the user is about to do. In an app this is the detail screen (`detail`) and the Play tap (`play`);
        //    the engine starts now, so it is ready when the start request goes out. The user asked for this start, so call
        //    `retryEnrollment` before `awaitPath` (on a direct-only device, before `mediaTransport`): it ends a device-limit or
        //    capability-unavailable refusal and resets the enrollment back-off's doubling, so this start enrolls again, as the
        //    user may have freed a device slot. Never call it from autoplay, a timer or a status change.
        await client.retryEnrollment()
        await client.noteIntent(.play)

        // 4. Act on the actions the client lists until none waits. The first one is `enroll`: call the server's enrollment
        //    with the node key and connection path the action carries, then answer it. This comes before the wait of step 5:
        //    the search for a direct path needs the ticket, and `awaitPath` answers no action.
        try await actOnActions(client)

        // What the start names, read with the app's own calls: the server's installation and the title's file. Read them
        // here, so that nothing sits between `mediaTransport` and the start.
        let body = try await startFields(config.itemID)

        // 5. Call `awaitPath`, then `mediaTransport` as the start request is encoded. On an automatic device `awaitPath` waits
        //    for the bundle's search for a direct path, up to 8 s from when the search began, and `mediaTransport` answers at
        //    once.
        try await client.awaitPath()
        let advice = try await client.mediaTransport()
        // A direct-only device that found no path must not start: a real app tells the user and offers the switch to Automatic.
        guard !advice.stop else { throw ServerProblem(code: "direct_only_stop") }
        let transport = advice.mediaTransport
        result.transport = transport.rawValue

        // 6. Start playback with that transport and open the plan the server answers with.
        let start = try await startPlayback(body, transport)
        let plan = try planObject(from: start)
        let route = try await client.openPlan(plan, authorization: MediaAuthorization(bearer: config.token))
        result.executor = route.executor.rawValue
        let stream = try streamInfo(in: route.plan)
        result.streamIsLoopback = stream.url.host == "127.0.0.1"
        result.streamProtocol = stream.protocol

        // 7. Play. A `gateway` plan's URLs are loopback URLs and carry no credential, and the player attaches none: the gateway
        //    sends the media authorization given to `openPlan` on every media request of the route. A regular plan (executor
        //    `app`) is the app's own request, so the app signs it as it signs the rest of its API calls.
        let player = try play(stream.url, executor: route.executor)
        self.player = player
        result.externalPlaybackAllowed = player.allowsExternalPlayback
        result.playedSeconds = try await waitUntilPlaying(player)

        // 8. The app's own stack talks to the server's regular origin. Record the protocol it negotiated: URLSession does
        //    not use HTTP/3 against an origin that advertises it, so on Apple the regular tier is HTTP/2 or HTTP/1.1.
        result.regularOriginProtocol = try await negotiatedProtocol()

        // 9. Keep acting on the status while playing, then end: stop the player, then close the plan.
        try await actOnActions(client)
        result.actionsSeen += try await client.status().actions.map { "\($0)" }
        player.pause()
        await client.closePlan(route)
    }

    /// One native-HLS plan, the second kind of plan a gateway carries: the same walk (start, open, play, close), with the
    /// plan's master playlist as the stream. Its playlists and segments need the app's headers like any other media request.
    private func playHLS(_ client: SiloDirectClient, _ itemID: String) async throws {
        // A second play is a new start the user asked for, with the calls of the first in the same order: `retryEnrollment`, the
        // intent, the actions it raises, then the wait. The engine parked when the first plan closed, so it searches for the
        // direct path again.
        await client.retryEnrollment()
        await client.noteIntent(.play)
        try await actOnActions(client)
        let body = try await startFields(itemID)
        try await client.awaitPath()
        let advice = try await client.mediaTransport()
        guard !advice.stop else { throw ServerProblem(code: "direct_only_stop") }
        let transport = advice.mediaTransport
        let start = try await startPlayback(body, transport)
        let plan = try planObject(from: start)
        let route = try await client.openPlan(plan, authorization: MediaAuthorization(bearer: config.token))
        result.hlsExecutor = route.executor.rawValue
        let stream = try streamInfo(in: route.plan)
        guard stream.protocol == "hls" else { throw ServerProblem(code: "not_an_hls_plan") }
        let hls = try play(stream.url, executor: route.executor)
        result.hlsPlayedSeconds = try await waitUntilPlaying(hls)
        hls.pause()
        await client.closePlan(route)
    }

    /// What a playback start says besides the transport: the server's installation, the profile, the title's file and what
    /// this player can play.
    private func startFields(_ itemID: String) async throws -> [String: Any] {
        let playback = try JSONSerialization.jsonObject(with: try await get("/api/v2/playback/capabilities")) as? [String: Any]
        let watch = try JSONSerialization.jsonObject(with: try await get("/api/v2/watch/\(itemID)")) as? [String: Any]
        guard let installationID = playback?["installation_id"] as? String,
              let fileID = (watch?["versions"] as? [[String: Any]])?.first?["file_id"] as? String,
              var body = try JSONSerialization.jsonObject(with: Data(Self.playerFields.utf8)) as? [String: Any]
        else { throw ServerProblem(code: "nothing_to_play") }
        body["installation_id"] = installationID
        body["profile_id"] = config.profileID
        body["file_id"] = fileID
        body["playback_attempt_id"] = UUID().uuidString // New for each start; a retry of one start repeats it.
        return body
    }

    /// Posts the start. Every start lists that the app authorizes media by header; a regular start also lists that it takes
    /// the proxy origins a plan names.
    private func startPlayback(_ fields: [String: Any], _ transport: MediaTransport) async throws -> Data {
        var features = ["header_authenticated_media_v1"]
        if transport == .regular { features.append("authorized_media_origins_v1") }
        var body = fields
        body["media_transport"] = transport.rawValue
        body["client_features"] = features
        return try await post("/api/v2/playback/start", body)
    }

    /// What every start of this player says, whatever the title: the protocol and what the player can play, the file as it
    /// is or as HLS. Silo requires all of it and refuses a field it does not know. A real app fills the two capability
    /// blocks from its decoders.
    private static let playerFields = """
        {
            "protocol_version": 3, "quality_preference": "auto", "subtitle_fidelity_preference": "compatible",
            "client_capabilities": {
                "video_evidence": "declared", "audio_evidence": "declared", "codecs_video": ["h264"],
                "codecs_video_hardware": [], "codecs_audio": ["aac"], "containers": ["mp4"], "hdr": false
            },
            "client_playback_context": {
                "protocol_version": 3, "form_factor": "phone", "app_version": "1", "device": {"platform": "ios"}, "output": {},
                "deliveries": {
                    "original_http": {
                        "enabled": true, "supported_on_device": true, "containers": ["mp4"], "video_codecs": ["h264"],
                        "audio_decode_codecs": ["aac"], "audio_passthrough_codecs": [], "features": [], "validated_claims": [],
                        "transformations": [], "auth_header_refresh": false,
                        "subtitles": {"embedded_text": false, "sidecar_text": false, "ass_styling": false,
                            "embedded_bitmap": false, "sidecar_bitmap": false, "font_attachments": false}
                    },
                    "hls": {
                        "enabled": true, "supported_on_device": true, "containers": [], "video_codecs": ["h264"],
                        "audio_decode_codecs": ["aac"], "audio_passthrough_codecs": [], "features": [], "validated_claims": [],
                        "transformations": [], "auth_header_refresh": false,
                        "subtitles": {"embedded_text": false, "sidecar_text": false, "ass_styling": false,
                            "embedded_bitmap": false, "sidecar_bitmap": false, "font_attachments": false}
                    }
                }
            }
        }
        """

    /// Each ID follows its own length in bytes, so no two pairs of IDs give one key.
    private func storageKey() async throws -> String {
        let server = try JSONSerialization.jsonObject(with: try await get("/api/v2/system/identity")) as? [String: Any]
        let account = try JSONSerialization.jsonObject(with: try await get("/api/v2/account/me")) as? [String: Any]
        guard let serverID = server?["server_id"] as? String, let accountID = account?["id"] as? String else {
            throw ServerProblem(code: "no_identity")
        }
        return "silo-direct-v1:" + [serverID, accountID].map { "\($0.utf8.count):\($0)" }.joined()
    }

    // MARK: Actions

    private func actOnActions(_ client: SiloDirectClient) async throws {
        for _ in 0..<20 {
            let waiting = try await client.status().actions
            guard let action = waiting.first else { return }
            switch action {
            case .enroll(let enrollment):
                // The action's `reason` is for the app's log. It never goes to the server.
                do {
                    let ticket = try await enroll(nodeKey: enrollment.nodeKey, connectionPath: enrollment.connectionPath.rawValue)
                    try await client.setTicket(enrollID: enrollment.enrollID, ticket: ticket.ticket, expiresAtUnixMs: ticket.expiresAtUnixMs)
                } catch let problem as ServerProblem {
                    try await client.enrollFailed(enrollID: enrollment.enrollID, code: problem.code)
                    return
                }
            case .refreshCapability:
                try await client.refreshCapability(String(decoding: try await get("/api/v2/capabilities/direct-connections"), as: UTF8.self))
            case .replan, .stopDirectOnly, .reopenPlans, .unknown:
                // A real app replans, stops or reopens here. The example plays one short stream and has no
                // network change to react to, so it records the action and leaves it.
                result.actionsSeen.append("\(action)")
                return
            }
        }
    }

    // MARK: Server calls (the app's own HTTP stack)

    private struct Ticket {
        let ticket: String
        let expiresAtUnixMs: Int64
    }

    struct ServerProblem: Error {
        let code: String
    }

    private func request(_ path: String, method: String = "GET", body: [String: Any]? = nil) throws -> URLRequest {
        var request = URLRequest(url: config.baseURL.appendingPathComponent(path))
        request.httpMethod = method
        request.setValue("Bearer \(config.token)", forHTTPHeaderField: "Authorization")
        request.setValue("example-device", forHTTPHeaderField: "X-Silo-Device-Id")
        // The household profile that is watching. Silo refuses capability, enrollment and playback calls without it. A profile
        // with a PIN also needs the X-Profile-Token that checking the PIN returns, which this example does not send.
        request.setValue(config.profileID, forHTTPHeaderField: "X-Profile-Id")
        if let body {
            request.setValue("application/json", forHTTPHeaderField: "Content-Type")
            request.httpBody = try JSONSerialization.data(withJSONObject: body)
        }
        return request
    }

    private func send(_ request: URLRequest) async throws -> Data {
        let (data, response) = try await http.data(for: request)
        guard let status = (response as? HTTPURLResponse)?.statusCode, (200...299).contains(status) else {
            let type = (try? JSONSerialization.jsonObject(with: data) as? [String: Any])?["type"] as? String
            throw ServerProblem(code: type?.split(separator: "/").last.map(String.init) ?? "unknown")
        }
        return data
    }

    private func get(_ path: String) async throws -> Data { try await send(request(path)) }

    private func post(_ path: String, _ body: [String: Any]) async throws -> Data { try await send(request(path, method: "POST", body: body)) }

    private func enroll(nodeKey: String, connectionPath: String) async throws -> Ticket {
        let data = try await post("/api/v2/direct-connections/enrollment", ["node_key": nodeKey, "connection_path": connectionPath])
        // Silo writes `expires_at` in RFC 3339 with milliseconds, and ISO8601DateFormatter reads one form only, with a fraction
        // or without. Dropping the fraction reads both, and ends the ticket less than a second early.
        guard let object = try JSONSerialization.jsonObject(with: data) as? [String: Any], let ticket = object["ticket"] as? String,
              let text = object["expires_at"] as? String,
              let expires = ISO8601DateFormatter().date(from: text.replacingOccurrences(of: #"\.[0-9]+"#, with: "", options: .regularExpression))
        else { throw ServerProblem(code: "enrollment_answer") }
        return Ticket(ticket: ticket, expiresAtUnixMs: Int64(expires.timeIntervalSince1970 * 1000))
    }

    // MARK: Plan and playback

    private func planObject(from start: Data) throws -> Data {
        guard let object = try JSONSerialization.jsonObject(with: start) as? [String: Any], let plan = object["playback_plan"] else {
            throw ServerProblem(code: "no_playback_plan")
        }
        return try JSONSerialization.data(withJSONObject: plan)
    }

    private func streamInfo(in plan: Data) throws -> (url: URL, protocol: String) {
        guard let object = try JSONSerialization.jsonObject(with: plan) as? [String: Any], let stream = object["stream"] as? [String: Any],
              let text = stream["url"] as? String
        else { throw ServerProblem(code: "no_stream_url") }
        // A gateway plan's URL is absolute. A regular plan's is a path under the saved base URL (/api/v2/...) or a proxy's URL.
        let resolved = text.hasPrefix("/") ? config.baseURL.absoluteString.trimmingCharacters(in: CharacterSet(charactersIn: "/")) + text : text
        guard let url = URL(string: resolved) else { throw ServerProblem(code: "no_stream_url") }
        return (url, stream["protocol"] as? String ?? "")
    }

    private func play(_ url: URL, executor: PlanRoute.Executor) throws -> AVPlayer {
        let asset: AVURLAsset
        if executor == .gateway {
            // The gateway sends the credentials, so the player attaches nothing: the loopback URL is all it needs.
            asset = AVURLAsset(url: url)
        } else if url.pathExtension == "m3u8" {
            let headers = ["Authorization": "Bearer \(config.token)", "X-Silo-Device-Id": "example-device"]
            // A regular HLS plan: AVFoundation fetches the playlists and every segment itself. A resource loader can answer a segment
            // only with a redirect, and a redirect carries no header, so this option is the way to put the app's headers on each
            // request. Apple does not document it as a supported key, and a gateway plan does not need it.
            asset = AVURLAsset(url: url, options: ["AVURLAssetHTTPHeaderFieldsKey": headers])
        } else {
            // Progressive: the header loader adds the headers through AVFoundation's documented resource loader (HeaderLoader.swift).
            let headers = ["Authorization": "Bearer \(config.token)", "X-Silo-Device-Id": "example-device"]
            let loader = HeaderLoader(headers: headers)
            guard let loaded = loader.asset(for: url) else { throw ServerProblem(code: "no_stream_url") }
            loaders.append(loader)
            asset = loaded
        }
        let player = AVPlayer(playerItem: AVPlayerItem(asset: asset))
        // AirPlay and other external playback would fetch the loopback URL from another device, where it does not exist.
        player.allowsExternalPlayback = executor != .gateway
        player.isMuted = true
        player.play()
        return player
    }

    // What the failed item and the header loader know, so the example's result says where playback stopped.
    private func failureDetail(of item: AVPlayerItem) -> String {
        var parts: [String] = []
        if let error = item.error as NSError? {
            parts.append("error \(error.domain) \(error.code) \(error.localizedDescription)")
            if let underlying = error.userInfo[NSUnderlyingErrorKey] as? NSError {
                parts.append("underlying \(underlying.domain) \(underlying.code) \(underlying.localizedDescription)")
            }
        }
        for event in item.errorLog()?.events.suffix(4) ?? [] {
            // The event's URI is a gateway URL on a Direct plan, which holds the route's token: it stays out of the log.
            parts.append("log status \(event.errorStatusCode) \(event.errorComment ?? "")")
        }
        return parts.joined(separator: " | ")
    }

    private func waitUntilPlaying(_ player: AVPlayer) async throws -> Double {
        for _ in 0..<150 {
            if let item = player.currentItem, item.status == .failed { throw PlaybackFailed(detail: failureDetail(of: item)) }
            let seconds = player.currentTime().seconds
            if seconds >= 1 { return seconds }
            try await Task.sleep(nanoseconds: 200_000_000)
        }
        throw PlaybackFailed(detail: "no progress in 30 s; " + (player.currentItem.map(failureDetail(of:)) ?? "no item"))
    }

    // MARK: Protocol record

    private func negotiatedProtocol() async throws -> String {
        final class Metrics: NSObject, URLSessionTaskDelegate, @unchecked Sendable {
            var name = ""
            func urlSession(_ session: URLSession, task: URLSessionTask, didFinishCollecting metrics: URLSessionTaskMetrics) {
                name = metrics.transactionMetrics.last?.networkProtocolName ?? ""
            }
        }
        let metrics = Metrics()
        let session = URLSession(configuration: .ephemeral, delegate: metrics, delegateQueue: nil)
        _ = try await session.data(for: request("/api/v2/system/identity"))
        return metrics.name
    }
}

/// A player item that failed, with what the item and the header loader reported.
struct PlaybackFailed: Error, CustomStringConvertible {
    let detail: String
    var description: String { "playback_failed: \(detail)" }
}
