import AVFoundation
import Foundation
import SiloDirect

/// What the example needs to reach a server. In a real app these come from the sign-in; here the build writes them into
/// Info.plist (ExampleBaseURL, ExampleToken, ExampleItem), so there is no login, browse or settings screen.
struct ExampleConfig {
    let baseURL: URL
    let token: String
    let itemID: String

    static func fromBundle() -> ExampleConfig? {
        func value(_ key: String) -> String? { Bundle.main.object(forInfoDictionaryKey: key) as? String }
        guard let base = value("ExampleBaseURL").flatMap(URL.init(string:)), let token = value("ExampleToken"), let item = value("ExampleItem") else {
            return nil
        }
        return ExampleConfig(baseURL: base, token: token, itemID: item)
    }
}

/// What the run saw, written to Documents/example-result.json for the CI job to read.
struct ExampleResult: Codable {
    var transport = ""
    var executor = ""
    /// Whether the stream URL is a loopback gateway URL. The URL holds a token (contract v1: never log a gateway URL).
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

/// The integration example: it walks contract v1 in order against a Silo server, and plays the result with AVPlayer.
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
        //    stored under it, so the same name finds the same key on the next launch.
        let client = try SiloDirectClient(baseURL: config.baseURL, deviceID: "example-device", storageKey: "\(config.baseURL.absoluteString)|example-account")
        do {
            try await playOnce(client)
            try await playHLS(client)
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
        //    the engine starts now, so it is ready when the start request goes out.
        await client.noteIntent(.play)

        // 4. Act on the actions the client lists until none waits. The first one is `enroll`: call the server's enrollment
        //    with the node key and connection path the action carries, then answer it.
        try await actOnActions(client)

        // 5. Ask for the media transport at the moment of the start request. An automatic device gets its answer at once
        //    and never waits, so the example gives the engine a few seconds to find the direct path first, as the time
        //    between a detail screen and a Play tap does in an app.
        await waitForDirectAdvice(client, seconds: 20)
        let transport = await client.mediaTransport()
        result.transport = transport.rawValue

        // 6. Start playback with that transport and open the plan the server answers with.
        let start = try await post("/api/v2/playback/start", ["item_id": config.itemID, "media_transport": transport.rawValue])
        let plan = try planObject(from: start)
        let openedPlanID = try planID(in: plan)
        let route = try await client.openPlan(plan)
        result.executor = route.executor.rawValue
        let stream = try streamInfo(in: route.plan)
        result.streamIsLoopback = stream.url.host == "127.0.0.1"
        result.streamProtocol = stream.protocol

        // 7. Play. A `gateway` plan's URLs are loopback URLs and carry no credential: attach the app's own headers to
        //    every media request, as the server expects them. The gateway forwards them to the server unchanged.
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
        await client.closePlan(openedPlanID)
    }

    /// One native-HLS plan, the second kind of plan a gateway carries: the same walk (start, open, play, close), with the
    /// plan's master playlist as the stream. Its playlists and segments need the app's headers like any other media request.
    private func playHLS(_ client: SiloDirectClient) async throws {
        // A second play is a new intent: the engine parked when the first plan closed, so it needs the intent and a moment to find
        // the direct path again, as the first play did. Asking at once gets the regular transport.
        await client.noteIntent(.play)
        await waitForDirectAdvice(client, seconds: 20)
        let transport = await client.mediaTransport()
        let start = try await post("/api/v2/playback/start", ["item_id": config.itemID + "-hls", "media_transport": transport.rawValue])
        let plan = try planObject(from: start)
        let openedPlanID = try planID(in: plan)
        let route = try await client.openPlan(plan)
        result.hlsExecutor = route.executor.rawValue
        let stream = try streamInfo(in: route.plan)
        guard stream.protocol == "hls" else { throw ServerProblem(code: "not_an_hls_plan") }
        let hls = try play(stream.url, executor: route.executor)
        result.hlsPlayedSeconds = try await waitUntilPlaying(hls)
        hls.pause()
        await client.closePlan(openedPlanID)
    }

    // MARK: Actions

    private func actOnActions(_ client: SiloDirectClient) async throws {
        for _ in 0..<20 {
            let waiting = try await client.status().actions
            guard let action = waiting.first else { return }
            switch action {
            case .enroll(_, _, let enrollID, _, let nodeKey, let connectionPath):
                // The action's `reason` is for the app's log. It never goes to the server.
                do {
                    let ticket = try await enroll(nodeKey: nodeKey, connectionPath: connectionPath)
                    try await client.setTicket(enrollID: enrollID, ticket: ticket.ticket, expiresAtUnixMs: ticket.expiresAtUnixMs)
                } catch let problem as ServerProblem {
                    try await client.enrollFailed(enrollID: enrollID, code: problem.code)
                    return
                }
            case .refreshCapability:
                try await client.setCapability(String(decoding: try await get("/api/v2/capabilities/direct-connections"), as: UTF8.self))
            case .replan, .stopDirectOnly, .regularSample, .reopenPlans, .unknown:
                // A real app replans, stops, samples or reopens here. The example plays one short stream and has no
                // network change to react to, so it records the action and leaves it.
                result.actionsSeen.append("\(action)")
                return
            }
        }
    }

    private func waitForDirectAdvice(_ client: SiloDirectClient, seconds: Int) async {
        for _ in 0..<(seconds * 5) {
            if let status = try? await client.status(), status.advice == "direct" { return }
            try? await Task.sleep(nanoseconds: 200_000_000)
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
        guard let object = try JSONSerialization.jsonObject(with: data) as? [String: Any], let ticket = object["ticket"] as? String,
              let expires = (object["expires_at"] as? String).flatMap({ ISO8601DateFormatter().date(from: $0) })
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

    private func planID(in plan: Data) throws -> String {
        guard let object = try JSONSerialization.jsonObject(with: plan) as? [String: Any], let id = object["plan_id"] as? String else {
            throw ServerProblem(code: "no_plan_id")
        }
        return id
    }

    private func streamInfo(in plan: Data) throws -> (url: URL, protocol: String) {
        guard let object = try JSONSerialization.jsonObject(with: plan) as? [String: Any], let stream = object["stream"] as? [String: Any],
              let text = stream["url"] as? String
        else { throw ServerProblem(code: "no_stream_url") }
        // A gateway plan's URL is absolute. A regular plan's is relative to the API root, as the server sent it.
        let resolved = text.hasPrefix("/") ? config.baseURL.absoluteString.trimmingCharacters(in: CharacterSet(charactersIn: "/")) + "/api/v2" + text : text
        guard let url = URL(string: resolved) else { throw ServerProblem(code: "no_stream_url") }
        return (url, stream["protocol"] as? String ?? "")
    }

    private func play(_ url: URL, executor: PlanRoute.Executor) throws -> AVPlayer {
        let headers = ["Authorization": "Bearer \(config.token)", "X-Silo-Device-Id": "example-device"]
        let asset: AVURLAsset
        if url.pathExtension == "m3u8" {
            // HLS: AVFoundation fetches the playlists and every segment itself. A resource loader can answer a segment only with a
            // redirect, and a redirect carries no header, so this option is the way to put the app's headers on each request.
            // Apple does not document it as a supported key (contract v1, step 6).
            asset = AVURLAsset(url: url, options: ["AVURLAssetHTTPHeaderFieldsKey": headers])
        } else {
            // Progressive: the header loader adds the headers through AVFoundation's documented resource loader (HeaderLoader.swift).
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
            parts.append("log \(event.uri ?? "-") status \(event.errorStatusCode) \(event.errorComment ?? "")")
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
        _ = try await session.data(for: request("/api/v2/health"))
        return metrics.name
    }
}

/// A player item that failed, with what the item and the header loader reported.
struct PlaybackFailed: Error, CustomStringConvertible {
    let detail: String
    var description: String { "playback_failed: \(detail)" }
}
