import Foundation
import ShunpikeDevice
import SiloDirectC

/// A call failed. `code` says what to do; `detail` is text for a log. A detail never holds a header value, a token or a URL
/// query.
public struct SiloDirectError: Error, Equatable, CustomStringConvertible, Sendable {
    public enum Code: String, Sendable {
        /// The answer or action named is no longer current. Read `status()` and act on what it lists.
        case stale
        /// The client is closed.
        case closed
        /// The plan cannot be carried on the direct path. Play it as the server planned it.
        case planNotRunnable = "plan_not_runnable"
        /// An argument is malformed.
        case invalidArgument = "invalid_argument"
        /// No direct path became ready in time.
        case notReady = "not_ready"
        /// Anything else.
        case `internal`
    }

    public let code: Code
    public let detail: String?

    public var description: String { detail.map { "\(code.rawValue): \($0)" } ?? code.rawValue }

    init(code: Code, detail: String? = nil) {
        self.code = code
        self.detail = detail
    }

    // The C library reports an error as its text: a code, then optionally ": " and a detail. Text that is not a code
    // becomes `internal` with no detail, because its text could name a URL.
    init(text: String) {
        let head = text.components(separatedBy: ": ").first ?? text
        guard let code = Code(rawValue: head) else {
            self.init(code: .internal)
            return
        }
        self.init(code: code, detail: text.count > head.count + 2 ? String(text.dropFirst(head.count + 2)) : nil)
    }
}

/// One server and one account's direct-media client.
///
/// The app keeps its own sign-in, HTTP stack and player. This client tells it when to enroll, which media transport to ask
/// for, and carries a direct plan's media through a loopback gateway; the app's API credentials never enter it.
/// `storageKey` is an opaque name for the server and the account, such as the base URL and the account ID joined (1 to 1024
/// bytes of UTF-8, no secrets). The device's node key is stored under it, so the same name always finds the same key, and
/// the key survives `close()`.
///
/// Calls that wait on the network run off the actor, so `status()` and the other quick calls never queue behind them.
/// `statuses` yields the current status first and the newest one after each change.
public actor SiloDirectClient {
    private let core: Core
    public nonisolated let statuses: AsyncStream<Status>

    public init(baseURL: URL, deviceID: String, storageKey: String) throws {
        Core.startPlatform()
        core = try Core(baseURL: baseURL.absoluteString, deviceID: deviceID, storageKey: storageKey)
        let (stream, continuation) = AsyncStream.makeStream(of: Status.self, bufferingPolicy: .bufferingNewest(1))
        statuses = stream
        core.watch(continuation)
    }

    /// Takes the capability document, as fetched. A document that cannot use Direct leaves every advice regular.
    public func setCapability(_ document: String) throws { try core.setCapability(document) }

    /// Sets the device's connection path. Call it with the setting's value at start and when it changes.
    public func setConnectionPath(_ path: ConnectionPath) { core.setConnectionPath(path.rawValue) }

    /// Says whether the app's Local route is active for this server.
    public func setLocalRoute(_ active: Bool) { core.setLocalRoute(active) }

    /// Answers an `enroll` action with the ticket the server gave. Throws `.stale` when the action was superseded.
    public func setTicket(enrollID: String, ticket: String, expiresAtUnixMs: Int64) throws {
        try core.setTicket(enrollID, ticket, expiresAtUnixMs)
    }

    /// Answers an `enroll` action with the problem code the server returned, such as `direct_device_limit`.
    public func enrollFailed(enrollID: String, code: String) throws { try core.enrollFailed(enrollID, code) }

    /// Reports what the user is about to do, so the engine is ready when the play starts.
    public func noteIntent(_ intent: Intent) { core.noteIntent(intent.rawValue) }

    /// The `media_transport` for the next playback start. On a direct-only device it waits up to the readiness budget.
    public nonisolated func mediaTransport() async -> MediaTransport {
        let core = core
        return await Task.detached { () -> MediaTransport in
            core.mediaTransport() == MediaTransport.direct.rawValue ? MediaTransport.direct : MediaTransport.regular
        }.value
    }

    /// Takes a `playback_plan` JSON and returns the route to play it by. A direct plan's URLs are loopback URLs.
    public nonisolated func openPlan(_ plan: Data) async throws -> PlanRoute {
        let core = core
        return try await Task.detached { try Wire.planRoute(from: try core.openPlan(String(decoding: plan, as: UTF8.self))) }.value
    }

    /// Ends a plan's route. Its loopback URLs stop working at once.
    public func closePlan(_ planID: String) { core.closePlan(planID) }

    /// Waits for a direct path and returns the one loopback URL of a speed probe that fetches `sizeBytes`.
    public nonisolated func openProbe(sizeBytes: Int64) async throws -> ProbeRoute {
        let core = core
        return try await Task.detached { try Wire.probeRoute(from: try core.openProbe(sizeBytes)) }.value
    }

    /// Records a finished speed reading.
    public func recordReading(_ reading: Reading) throws {
        guard let data = try? JSONEncoder().encode(reading) else { throw SiloDirectError(code: .invalidArgument) }
        try core.recordReading(String(decoding: data, as: UTF8.self))
    }

    /// The direct and regular readings side by side.
    public func speedComparison() throws -> Comparison { try Wire.decode(Comparison.self, from: try core.speedComparison()) }

    /// The current status, with every action that waits for the app.
    public func status() throws -> Status { try core.readStatus() }

    /// Ends the client. The node key stays stored. Closing twice does nothing.
    public func close() { core.close() }

    /// What the package's own checks need to set up and to see: a shorter wait for the status stream, a failing key save, and the
    /// C handle of the newest client.
    @_spi(Testing) public static func setWaitTimeoutMs(_ ms: Int64) { Core.waitTimeoutMs = ms }
    @_spi(Testing) public static var failKeySaves: Bool {
        get { Core.failKeySaves }
        set { Core.failKeySaves = newValue }
    }
    @_spi(Testing) public static var newestHandle: UInt { Core.newestHandle }

    /// Says whether the app plays a `gateway` plan's media in the background (audio or Picture in Picture). Call it with
    /// `true` for as long as that plays and with `false` after; otherwise the bundle closes its loopback listener when
    /// the app leaves the foreground. The state is process-wide, so the call belongs to no client.
    public static func setBackgroundMedia(_ playing: Bool) { PlatformObserver.shared.setBackgroundMedia(playing) }

    /// Tells the engine that the network changed in a way the OS does not announce. Call it after the user grants the
    /// Local Network permission, so a Local path the missing permission blocked is tried again. The state is
    /// process-wide, so the call belongs to no client.
    public static func reportNetworkChange() { PlatformObserver.shared.reportNetworkChange() }
}

/// Everything that touches the C library, behind one lock where state is mutable. The actor only gives the calls an owner.
final class Core: @unchecked Sendable {
    private let handle: UInt
    private let keys: NodeKeyStore
    private let lock = NSLock()
    private var savedKey: Data
    private var closed = false

    // The platform state is process-wide: one observer serves every client.
    private static let platformOnce: Void = {
        PlatformObserver.shared.start { state in
            withMutableCString(state) { silodirect_set_platform($0) }
        }
    }()

    static func startPlatform() { _ = platformOnce }

    /// How long one wait for a change lasts. Only the package's own checks shorten it.
    nonisolated(unsafe) static var waitTimeoutMs: Int64 = 30_000
    nonisolated(unsafe) static var failKeySaves = false
    nonisolated(unsafe) static var newestHandle: UInt = 0

    init(baseURL: String, deviceID: String, storageKey: String) throws {
        guard let keys = NodeKeyStore(storageKey: storageKey) else {
            throw SiloDirectError(code: .invalidArgument, detail: "the storage key is 1 to 1024 bytes of UTF-8")
        }
        self.keys = keys
        let stored: Data?
        do {
            stored = try keys.load()
        } catch {
            throw SiloDirectError(code: .internal, detail: "the node key store failed: \(error)")
        }
        var handle: UInt = 0
        var key = [UInt8](stored ?? Data())
        let err = withMutableCString(baseURL) { base in
            withMutableCString(deviceID) { device in
                key.withUnsafeMutableBufferPointer { silodirect_new(base, device, $0.baseAddress, Int32($0.count), &handle) }
            }
        }
        try Core.check(err)
        self.handle = handle
        Core.newestHandle = handle
        savedKey = stored ?? Data()
        do {
            try persistKey()
        } catch {
            // The client is not handed out, so nothing else can close it: it would keep its goroutines and its handle.
            Core.take(silodirect_close(handle))
            throw error
        }
    }

    // MARK: Calls

    func setCapability(_ document: String) throws { try Core.check(withMutableCString(document) { silodirect_set_capability(handle, $0) }) }
    func setConnectionPath(_ path: String) { withMutableCString(path) { silodirect_set_connection_path(handle, $0) } }
    func setLocalRoute(_ active: Bool) { silodirect_set_local_route(handle, active ? 1 : 0) }

    func setTicket(_ enrollID: String, _ ticket: String, _ expiresAtUnixMs: Int64) throws {
        try Core.check(withMutableCString(enrollID) { id in withMutableCString(ticket) { silodirect_set_ticket(handle, id, $0, expiresAtUnixMs) } })
    }

    func enrollFailed(_ enrollID: String, _ code: String) throws {
        try Core.check(withMutableCString(enrollID) { id in withMutableCString(code) { silodirect_enroll_failed(handle, id, $0) } })
    }

    func noteIntent(_ kind: String) { withMutableCString(kind) { silodirect_note_intent(handle, $0) } }

    func mediaTransport() -> String { Core.take(silodirect_media_transport(handle)) ?? MediaTransport.regular.rawValue }

    func openPlan(_ plan: String) throws -> String { try Core.result { out in withMutableCString(plan) { silodirect_open_plan(handle, $0, &out) } } }
    func closePlan(_ planID: String) { withMutableCString(planID) { silodirect_close_plan(handle, $0) } }
    func openProbe(_ sizeBytes: Int64) throws -> String { try Core.result { out in silodirect_open_probe(handle, sizeBytes, &out) } }
    func recordReading(_ reading: String) throws { try Core.check(withMutableCString(reading) { silodirect_record_reading(handle, $0) }) }
    func speedComparison() throws -> String {
        guard let text = Core.take(silodirect_speed_comparison(handle)) else { throw SiloDirectError(code: .closed) }
        return text
    }

    func readStatus() throws -> Status {
        guard let text = Core.take(silodirect_status(handle)) else { throw SiloDirectError(code: .closed) }
        let status = try Wire.decode(Status.self, from: text)
        // A node key rotation shows up as a new enroll action: store the key before the app can enroll with it.
        if status.actions.contains(where: { if case .enroll = $0 { return true } else { return false } }) { try persistKey() }
        return status
    }

    func close() {
        lock.lock()
        let first = !closed
        closed = true
        lock.unlock()
        if first { Core.take(silodirect_close(handle)) }
    }

    /// One thread waits for changes and refreshes the stream; `Status` holds the actions, so a missed wake loses nothing.
    func watch(_ continuation: AsyncStream<Status>.Continuation) {
        let initial = try? readStatus()
        if let first = initial { continuation.yield(first) }
        let thread = Thread { [self] in
            var last = initial
            var generation: Int64 = 0
            while !isClosed {
                let err = silodirect_wait_change(handle, Core.waitTimeoutMs, &generation)
                if let text = Core.take(err) {
                    if SiloDirectError(text: text).code == .closed { break }
                    Thread.sleep(forTimeInterval: 1) // an unexpected failure must not spin
                    continue
                }
                // A wait that times out with no change returns without an error: the status is the one already yielded.
                if let status = try? readStatus(), status != last {
                    last = status
                    continuation.yield(status)
                }
            }
            continuation.finish()
        }
        thread.name = "silodirect-wait"
        thread.start()
    }

    private var isClosed: Bool {
        lock.lock()
        defer { lock.unlock() }
        return closed
    }

    // MARK: Node key

    private func persistKey() throws {
        lock.lock()
        defer { lock.unlock() }
        var buffer = [UInt8](repeating: 0, count: 32)
        guard silodirect_node_key(handle, &buffer) == 32 else { return }
        let key = Data(buffer)
        guard key != savedKey else { return }
        if Core.failKeySaves { throw SiloDirectError(code: .internal, detail: "the node key store failed: a check refused the save") }
        do {
            try keys.save(key)
        } catch {
            throw SiloDirectError(code: .internal, detail: "the node key store failed: \(error)")
        }
        savedKey = key
    }

    // MARK: C strings

    /// Copies and frees a library string; nil for NULL.
    @discardableResult
    static func take(_ p: UnsafeMutablePointer<CChar>?) -> String? {
        guard let p else { return nil }
        defer { silodirect_free(p) }
        return String(cString: p)
    }

    static func check(_ err: UnsafeMutablePointer<CChar>?) throws {
        if let text = take(err) { throw SiloDirectError(text: text) }
    }

    /// Runs a call that returns an error and writes a result string through its out-parameter.
    static func result(_ call: (inout UnsafeMutablePointer<CChar>?) -> UnsafeMutablePointer<CChar>?) throws -> String {
        var out: UnsafeMutablePointer<CChar>?
        try check(call(&out))
        guard let text = take(out) else { throw SiloDirectError(code: .internal) }
        return text
    }
}

/// The library's header takes `char *`, not `const char *`; this gives a call a private mutable copy of `s`.
func withMutableCString<R>(_ s: String, _ body: (UnsafeMutablePointer<CChar>) -> R) -> R {
    var bytes = Array(s.utf8CString)
    return bytes.withUnsafeMutableBufferPointer { body($0.baseAddress!) }
}
