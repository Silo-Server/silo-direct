import Foundation

// The typed form of the JSON shapes in contract/v1.schema.json. Each decoder reads the fields the schema names and ignores
// the rest, so a field that a later contract version adds changes nothing here.

/// A connection path setting of the device.
public enum ConnectionPath: String, Sendable {
    case automatic
    case directOnly = "direct_only"
}

/// What the user is about to do.
public enum Intent: String, Sendable {
    case detail
    case play
}

/// The `media_transport` value of a playback start.
public enum MediaTransport: String, Sendable {
    case direct
    case regular
}

/// A route for one plan.
public struct PlanRoute: Sendable {
    public enum Executor: String, Sendable {
        /// Play the plan's URLs as they are, through the loopback gateway.
        case gateway
        /// The plan is regular: fetch it yourself.
        case app
    }

    /// The playback plan JSON to play, with its URLs already rewritten for `executor`.
    public let plan: Data
    public let executor: Executor
    /// Fetch with HTTP/1.1 only. Meaningful for an `app` plan.
    public let requireHTTP11: Bool
}

/// The one loopback URL of a speed probe. It serves one GET.
public struct ProbeRoute: Sendable {
    public let url: URL
}

/// A finished speed reading. `transport` is the JSON field `class`.
public struct Reading: Sendable, Equatable {
    public enum Transport: String, Codable, Sendable { case direct, regular }
    public enum Source: String, Codable, Sendable { case manual, quick, sample }
    public enum HTTPProtocol: String, Codable, Sendable { case h1, h2, h3 }

    public var transport: Transport
    public var kbps: Int64
    public var bytes: Int64
    public var ms: Int64
    public var startedUnixMs: Int64
    public var lanes: Int
    public var source: Source
    public var httpProtocol: HTTPProtocol
    public var lowerBound: Bool
    /// The `regularSample` action's sample ID when `source` is `.sample`, else empty.
    public var sampleID: String

    public init(transport: Transport, kbps: Int64, bytes: Int64, ms: Int64, startedUnixMs: Int64, lanes: Int, source: Source, httpProtocol: HTTPProtocol, lowerBound: Bool, sampleID: String = "") {
        self.transport = transport
        self.kbps = kbps
        self.bytes = bytes
        self.ms = ms
        self.startedUnixMs = startedUnixMs
        self.lanes = lanes
        self.source = source
        self.httpProtocol = httpProtocol
        self.lowerBound = lowerBound
        self.sampleID = sampleID
    }
}

extension Reading: Codable {
    private enum Key: String, CodingKey {
        case transport = "class", kbps, bytes, ms, startedUnixMs = "started_unix_ms", lanes, source, httpProtocol = "protocol", lowerBound = "lower_bound", sampleID = "sample_id"
    }

    public init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: Key.self)
        self.init(
            transport: try c.decode(Transport.self, forKey: .transport),
            kbps: try c.decode(Int64.self, forKey: .kbps),
            bytes: try c.decode(Int64.self, forKey: .bytes),
            ms: try c.decode(Int64.self, forKey: .ms),
            startedUnixMs: try c.decode(Int64.self, forKey: .startedUnixMs),
            lanes: try c.decode(Int.self, forKey: .lanes),
            source: try c.decode(Source.self, forKey: .source),
            httpProtocol: try c.decode(HTTPProtocol.self, forKey: .httpProtocol),
            lowerBound: try c.decode(Bool.self, forKey: .lowerBound),
            sampleID: try c.decodeIfPresent(String.self, forKey: .sampleID) ?? ""
        )
    }

    public func encode(to encoder: Encoder) throws {
        var c = encoder.container(keyedBy: Key.self)
        try c.encode(transport, forKey: .transport)
        try c.encode(kbps, forKey: .kbps)
        try c.encode(bytes, forKey: .bytes)
        try c.encode(ms, forKey: .ms)
        try c.encode(startedUnixMs, forKey: .startedUnixMs)
        try c.encode(lanes, forKey: .lanes)
        try c.encode(source, forKey: .source)
        try c.encode(httpProtocol, forKey: .httpProtocol)
        try c.encode(lowerBound, forKey: .lowerBound)
        try c.encode(sampleID, forKey: .sampleID)
    }
}

/// A reading with its age.
public struct ComparedReading: Sendable, Equatable {
    public let reading: Reading
    public let ageSeconds: Int64
}

/// The direct and regular readings side by side. A reading is nil when none is held.
public struct Comparison: Sendable, Equatable {
    public let direct: ComparedReading?
    public let regular: ComparedReading?
    public let comparable: Bool
    public let reason: String
}

/// Something the client needs the app to do. It stays in `Status.actions` until the call that answers it.
public enum Action: Sendable, Equatable {
    /// Enroll the device: call the server's enrollment with `nodeKey` and `connectionPath`, then `setTicket` or
    /// `enrollFailed` with `enrollID`. `reason` is `missing`, `renew`, `invalid_token`, `connection_path_changed` or
    /// `key_rotated`; never send it to the server. `nodeKey` is the public key as the server's enrollment takes it.
    case enroll(id: String, generation: Int64, enrollID: String, reason: String, nodeKey: String, connectionPath: String)
    /// Fetch the capability document again and call `setCapability`.
    case refreshCapability(id: String, generation: Int64)
    /// Replan `planID` as a regular plan (`media_transport: regular`). `reason` is `path_lost`, `direct_unavailable`,
    /// `no_path` or `udp_slow`; never send it to the server.
    case replan(id: String, generation: Int64, planID: String, requireHTTP11: Bool, reason: String)
    /// The device is direct-only and the direct path ended: stop playing `planID` and say so.
    case stopDirectOnly(id: String, generation: Int64, planID: String)
    /// Fetch a short regular sample of `planID`, then `recordReading` it with `sampleID`.
    case regularSample(id: String, generation: Int64, sampleID: String, planID: String, maxBytes: Int64, maxMs: Int64, requireHTTP11: Bool)
    /// The loopback port changed: call `openPlan` again for each of `planIDs` and restart those plans.
    case reopenPlans(id: String, generation: Int64, planIDs: [String])
    /// An action type that a later contract version adds. Skip it.
    case unknown(id: String, generation: Int64, type: String)

    public var id: String {
        switch self {
        case .enroll(let id, _, _, _, _, _), .refreshCapability(let id, _), .replan(let id, _, _, _, _), .stopDirectOnly(let id, _, _),
             .regularSample(let id, _, _, _, _, _, _), .reopenPlans(let id, _, _), .unknown(let id, _, _):
            return id
        }
    }
}

/// A snapshot of the client. `generation` rises with every change.
public struct Status: Sendable, Equatable {
    public let generation: Int64
    /// `off`, `starting`, `active` or `quiet`.
    public let engine: String
    /// `local`, `direct`, `direct_mapped` or `regular`.
    public let path: String
    /// `direct` or `regular`: the `media_transport` for the next start.
    public let advice: String
    /// Empty, or why `advice` is regular.
    public let adviceReason: String
    /// `udp_blocked`, `udp_slow` and `direct_unavailable` while each holds, and `local_network_denied` on Android when the OS
    /// refused a send to the local network (Apple never reports it). For the app's own UI and logs.
    public let facts: [String]
    public let lowPower: Bool
    public let actions: [Action]
}

// MARK: Decoding

private struct AnyKey: CodingKey {
    var stringValue: String
    var intValue: Int? { nil }
    init(_ value: String) { stringValue = value }
    init?(stringValue: String) { self.stringValue = stringValue }
    init?(intValue: Int) { nil }
}

extension Action: Decodable {
    public init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: AnyKey.self)
        func string(_ key: String) throws -> String { try c.decode(String.self, forKey: AnyKey(key)) }
        func int(_ key: String) throws -> Int64 { try c.decode(Int64.self, forKey: AnyKey(key)) }
        func bool(_ key: String) throws -> Bool { try c.decode(Bool.self, forKey: AnyKey(key)) }
        let id = try string("id")
        let generation = try int("generation")
        let type = try string("type")
        switch type {
        case "enroll":
            self = .enroll(id: id, generation: generation, enrollID: try string("enroll_id"), reason: try string("reason"), nodeKey: try string("node_key"), connectionPath: try string("connection_path"))
        case "refresh_capability":
            self = .refreshCapability(id: id, generation: generation)
        case "replan":
            self = .replan(id: id, generation: generation, planID: try string("plan_id"), requireHTTP11: try bool("require_http11"), reason: try string("reason"))
        case "stop_direct_only":
            self = .stopDirectOnly(id: id, generation: generation, planID: try string("plan_id"))
        case "regular_sample":
            self = .regularSample(id: id, generation: generation, sampleID: try string("sample_id"), planID: try string("plan_id"), maxBytes: try int("max_bytes"), maxMs: try int("max_ms"), requireHTTP11: try bool("require_http11"))
        case "reopen_plans":
            self = .reopenPlans(id: id, generation: generation, planIDs: try c.decode([String].self, forKey: AnyKey("plan_ids")))
        default:
            self = .unknown(id: id, generation: generation, type: type)
        }
    }
}

extension Status: Decodable {
    public init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: AnyKey.self)
        self.init(
            generation: try c.decode(Int64.self, forKey: AnyKey("generation")),
            engine: try c.decode(String.self, forKey: AnyKey("engine")),
            path: try c.decode(String.self, forKey: AnyKey("path")),
            advice: try c.decode(String.self, forKey: AnyKey("advice")),
            adviceReason: try c.decodeIfPresent(String.self, forKey: AnyKey("advice_reason")) ?? "",
            facts: try c.decodeIfPresent([String].self, forKey: AnyKey("facts")) ?? [],
            lowPower: try c.decodeIfPresent(Bool.self, forKey: AnyKey("low_power")) ?? false,
            actions: try c.decodeIfPresent([Action].self, forKey: AnyKey("actions")) ?? []
        )
    }
}

extension Comparison: Decodable {
    public init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: AnyKey.self)
        func compared(_ key: String) throws -> ComparedReading? {
            guard c.contains(AnyKey(key)) else { return nil }
            let reading = try c.decode(Reading.self, forKey: AnyKey(key))
            let age = try c.nestedContainer(keyedBy: AnyKey.self, forKey: AnyKey(key)).decodeIfPresent(Int64.self, forKey: AnyKey("age_s")) ?? 0
            return ComparedReading(reading: reading, ageSeconds: age)
        }
        self.init(
            direct: try compared("direct"),
            regular: try compared("regular"),
            comparable: try c.decode(Bool.self, forKey: AnyKey("comparable")),
            reason: try c.decodeIfPresent(String.self, forKey: AnyKey("reason")) ?? ""
        )
    }
}

enum Wire {
    static func decode<T: Decodable>(_ type: T.Type, from text: String) throws -> T {
        do {
            return try JSONDecoder().decode(type, from: Data(text.utf8))
        } catch {
            throw SiloDirectError(code: .internal, detail: "the client returned JSON the package cannot read")
        }
    }

    static func planRoute(from text: String) throws -> PlanRoute {
        guard let object = try? JSONSerialization.jsonObject(with: Data(text.utf8)) as? [String: Any],
              let plan = object["plan"], JSONSerialization.isValidJSONObject(plan),
              let executor = (object["executor"] as? String).flatMap(PlanRoute.Executor.init(rawValue:)),
              let http11 = object["require_http11"] as? Bool,
              let data = try? JSONSerialization.data(withJSONObject: plan)
        else { throw SiloDirectError(code: .internal, detail: "the client returned a plan route the package cannot read") }
        return PlanRoute(plan: data, executor: executor, requireHTTP11: http11)
    }

    static func probeRoute(from text: String) throws -> ProbeRoute {
        struct Probe: Decodable { let url: String }
        guard let url = URL(string: try decode(Probe.self, from: text).url) else {
            throw SiloDirectError(code: .internal, detail: "the client returned a probe URL the package cannot read")
        }
        return ProbeRoute(url: url)
    }
}
