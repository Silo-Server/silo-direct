import Foundation
import ShunpikeDevice
import SiloDirectC

/// What a failed call asks the app to do. A later bundle can add a code, so switch over it with a `default`.
public struct ErrorCode: RawRepresentable, Hashable, Sendable {
    public let rawValue: String

    public init(rawValue: String) { self.rawValue = rawValue }

    /// The answer or action named is no longer current. Read `status()` and act on what it lists.
    public static let stale = ErrorCode(rawValue: "stale")
    /// The client is closed.
    public static let closed = ErrorCode(rawValue: "closed")
    /// The plan cannot be carried on the direct path. Unless the Local route is active, the action that recovers it is in
    /// `status()`.
    public static let planNotRunnable = ErrorCode(rawValue: "plan_not_runnable")
    /// An argument is malformed.
    public static let invalidArgument = ErrorCode(rawValue: "invalid_argument")
    /// No direct path became ready in time.
    public static let notReady = ErrorCode(rawValue: "not_ready")
    /// Anything else.
    public static let `internal` = ErrorCode(rawValue: "internal")

    /// The codes this package knows. Only these keep the detail that the native error carries.
    static let known: Set<String> = ["stale", "closed", "plan_not_runnable", "invalid_argument", "not_ready", "internal"]
}

/// A call failed. `code` says what to do; `detail` is text for a log. A detail never holds a header value, a token or a URL
/// query.
public struct SiloDirectError: Error, Equatable, CustomStringConvertible, Sendable {
    public let code: ErrorCode
    public let detail: String?

    public var description: String { detail.map { "\(code.rawValue): \($0)" } ?? code.rawValue }

    init(code: ErrorCode, detail: String? = nil) {
        self.code = code
        self.detail = detail
    }

    /// What a call throws for an error of the C library, whose text is JSON: `{"code":"<code>","detail":"<detail>"}`, with no
    /// detail member when there is none. A known code keeps its detail, which the Go side has redacted. An unknown code in the
    /// shape of a code keeps only the code, because a well-formed code does not vouch for its detail. Text that is not that JSON
    /// is `internal` with no detail, because it could name a URL. The code `cancelled` is the native side's answer to a cancelled
    /// call, so it is Swift's `CancellationError`.
    @_spi(Testing) public static func native(_ text: String) -> Error {
        struct Wire: Decodable {
            let code: String
            let detail: String?
        }
        guard let wire = try? JSONDecoder().decode(Wire.self, from: Data(text.utf8)) else { return SiloDirectError(code: .internal) }
        if wire.code == "cancelled" { return CancellationError() }
        if ErrorCode.known.contains(wire.code) {
            return SiloDirectError(code: ErrorCode(rawValue: wire.code), detail: wire.detail.flatMap { $0.isEmpty ? nil : $0 })
        }
        return SiloDirectError(code: isCodeShaped(wire.code) ? ErrorCode(rawValue: wire.code) : .internal)
    }

    /// `^[a-z][a-z0-9_]{0,63}$`.
    private static func isCodeShaped(_ text: String) -> Bool {
        let bytes = Array(text.utf8)
        guard (1...64).contains(bytes.count), (0x61...0x7a).contains(bytes[0]) else { return false }
        return bytes.dropFirst().allSatisfy { (0x61...0x7a).contains($0) || (0x30...0x39).contains($0) || $0 == 0x5f }
    }
}

/// One server and one account's direct-media client.
///
/// The app keeps its own sign-in, HTTP stack and player. This client tells it when to enroll, which media transport to ask
/// for, and carries a direct plan's media through a loopback gateway. The app gives it two credentials: the enrollment ticket
/// (`setTicket`), for coordination and regular-path speed checks, and the `MediaAuthorization` of `openPlan` and `openProbe`.
/// The app's API session never enters it.
/// `storageKey` is an opaque name for one server and one account (1 to 1024 bytes of UTF-8, no secrets): build it from the
/// server's `server_id` and the account's ID with an encoding that cannot be read two ways, so every verified address of one
/// server shares it. The device's node key is stored under it, so the same name always finds the same key, and the key
/// survives `close()`.
///
/// Calls that wait on the network run off the actor, so `status()` and the other quick calls never queue behind them.
/// Each `statuses()` call is its own stream: it yields the current status first and the newest one after each change.
public actor SiloDirectClient {
    private let core: Core

    /// Makes the client. It reads and writes the node key store, which the actor's executor does, not the caller's thread.
    public init(baseURL: URL, deviceID: String, storageKey: String) async throws {
        try await self.init(baseURL: baseURL, deviceID: deviceID, storageKey: storageKey, hooks: TestHooks())
    }

    /// What the package's own checks set per client: a shorter wait for the status stream, a replacement for the node key save,
    /// and a view of the C handle before the constructor can fail. A client made by the plain initializer has none of them.
    @_spi(Testing) public struct TestHooks: Sendable {
        public var waitTimeoutMs: Int64 = 30_000
        public var saveKey: (@Sendable (Data) throws -> Void)?
        public var onHandle: (@Sendable (UInt) -> Void)?
        /// Runs in `openPlan` with the staged plan's handle, after the plan is staged and decoded and before the cancellation
        /// check that decides whether it goes live.
        public var beforeCommit: (@Sendable (String) -> Void)?
        /// Runs on the wait thread each time a wait ends with a change or a timeout, before it reads the status.
        public var onWake: (@Sendable () -> Void)?
        /// Runs in each status read, after the status is read and before the node key is read.
        public var afterStatusRead: (@Sendable () -> Void)?
        /// Runs in each status read, after the `enroll` actions are filtered and before the status is published.
        public var beforePublish: (@Sendable () -> Void)?
        public init() {}
    }

    @_spi(Testing) public init(baseURL: URL, deviceID: String, storageKey: String, hooks: TestHooks) async throws {
        Core.startPlatform()
        core = try Core(baseURL: baseURL.absoluteString, deviceID: deviceID, storageKey: storageKey, hooks: hooks)
        core.watch()
    }

    /// A stream of the status: the current one first, then the newest after each change, so a slow reader skips to the newest and
    /// never sees an older one. Each call makes its own stream, and cancelling one leaves the others. Every stream ends after
    /// `close()`, with the status that `close()` read last.
    public nonisolated func statuses() -> AsyncStream<Status> { core.hub.subscribe() }

    /// Takes the capability document, as fetched. A document that cannot use Direct leaves every advice regular.
    public func setCapability(_ document: String) async throws { try core.setCapability(document) }

    /// Takes a capability document fetched again for the same sign-in. A device-limit refusal holds while the document names
    /// the same Direct server details.
    public func refreshCapability(_ document: String) async throws { try core.refreshCapability(document) }

    /// Sets the device's connection path. Call it with the setting's value at start and when it changes.
    public func setConnectionPath(_ path: ConnectionPath) { core.setConnectionPath(path.rawValue) }

    /// Says whether the app's Local route is active for this server.
    public func setLocalRoute(_ active: Bool) { core.setLocalRoute(active) }

    /// Answers an `enroll` action with the ticket the server gave. Throws `.stale` when the action was superseded.
    public func setTicket(enrollID: String, ticket: String, expiresAtUnixMs: Int64) async throws {
        try core.setTicket(enrollID, ticket, expiresAtUnixMs)
    }

    /// Answers an `enroll` action with the problem code the server returned, such as `direct_device_limit`.
    public func enrollFailed(enrollID: String, code: String) async throws { try core.enrollFailed(enrollID, code) }

    /// Reports what the user is about to do, so the engine is ready when the play starts.
    public func noteIntent(_ intent: Intent) { core.noteIntent(intent.rawValue) }

    /// Ends a device-limit refusal, so this start enrolls again. Call it on a start or speed test the user asked for, never from
    /// autoplay or a timer. It leaves a session-expired refusal in place.
    public func retryEnrollment() { core.retryEnrollment() }

    /// Keeps the engine running while the app is in the foreground and this client's account is in use.
    public func setKeepWarm(_ on: Bool) { core.setKeepWarm(on) }

    /// The `media_transport` for the next playback start, and whether to send a start at all. On a direct-only device it waits a
    /// time the bundle sets for enrollment and a path; on an automatic device it answers at once, and `awaitPath()` is the wait.
    /// Cancelling the task ends the wait and throws `CancellationError`. Throws `.closed` after `close()`.
    public nonisolated func mediaTransport() async throws -> TransportAdvice {
        let core = core
        let callID = core.nextCallID()
        return try await withTaskCancellationHandler {
            try await Core.waiting { try Wire.decode(TransportAdvice.self, from: try core.mediaTransport(callID)) }
        } onCancel: {
            core.cancel(callID)
        }
    }

    /// Waits on an automatic device for the bundle's search for a direct path, and counts as a play intent. Returns once a start
    /// can be encoded; read `mediaTransport()` after it. Returns at once on a direct-only device and while the app is in the
    /// background. Cancelling the task ends the wait and throws `CancellationError`. Throws `.closed` after `close()`.
    public nonisolated func awaitPath() async throws {
        let core = core
        let callID = core.nextCallID()
        try await withTaskCancellationHandler {
            try await Core.waiting { try core.awaitPath(callID) }
        } onCancel: {
            core.cancel(callID)
        }
    }

    /// Takes a `playback_plan` JSON and returns the route to play it by. A direct plan's URLs are loopback URLs, and the
    /// gateway sends `authorization` on every media request of the route, so the player attaches nothing to them.
    ///
    /// The plan is staged first and goes live only if the task is still not cancelled once it is staged. Cancelling the task
    /// ends the wait and throws `CancellationError`; whatever plays keeps playing, because only a plan that goes live replaces
    /// it. A cancellation that comes after the plan went live is too late: the call returns the route, and closing it is the
    /// caller's. The call waits off the caller's thread itself, so call it directly and do not move it to another task or
    /// queue of your own.
    public nonisolated func openPlan(_ plan: Data, authorization: MediaAuthorization) async throws -> PlanRoute {
        let core = core
        let text = String(decoding: plan, as: UTF8.self)
        let credentials = try authorization.json()
        let callID = core.nextCallID()
        return try await withTaskCancellationHandler {
            let staged = try await Core.waiting { try core.stagePlan(callID, text, credentials) }
            // No suspension point from here to the activation: a cancellation either comes before the check or comes too late.
            return try core.commitPlan(staged)
        } onCancel: {
            core.cancel(callID)
        }
    }

    /// Ends the open that `route` names, and no other: a route that a newer open replaced, or one that is not live, does
    /// nothing. Its loopback URLs stop working at once.
    public func closePlan(_ route: PlanRoute) { core.closePlan(route.handle) }

    /// Gives the live open that `route` names a new media authorization, as when the app's token refreshes. It takes effect on
    /// requests that start after the call; a request in flight keeps the old one. `streamHeaders` nil keeps the stream's headers.
    /// Throws `.stale` when the route is not live, and does nothing for a regular plan, whose requests the app signs itself.
    public func updateAuthorization(_ route: PlanRoute, _ authorization: MediaAuthorization) throws {
        try core.updateAuthorization(route.handle, try authorization.json())
    }

    /// Retires an action the app has handled or declines. `planID` retires only that plan's entry of a `reopenPlans` action;
    /// the action stays while other plans remain. It closes no route. Throws `.stale` when the action or the entry is gone.
    public func dismissAction(_ actionID: String, planID: String? = nil) throws { try core.dismissAction(actionID, planID ?? "") }

    /// Waits for a direct path and returns the one loopback URL of a speed probe that fetches `sizeBytes`. The gateway sends
    /// `authorization` and the device ID on the probe's one request. Cancelling the task ends the wait and throws
    /// `CancellationError`.
    public nonisolated func openProbe(sizeBytes: Int64, authorization: MediaAuthorization) async throws -> ProbeRoute {
        let core = core
        let credentials = try authorization.json()
        let callID = core.nextCallID()
        return try await withTaskCancellationHandler {
            try await Core.waiting { try Wire.probeRoute(from: try core.openProbe(callID, sizeBytes, credentials)) }
        } onCancel: {
            core.cancel(callID)
        }
    }

    /// The current status, with every action that waits for the app.
    public func status() throws -> Status { try core.readStatus() }

    /// Ends the client. The node key stays stored. Closing twice does nothing. After it, every call that answers, opens or waits
    /// throws `.closed` (a wait that is in progress ends with it), the setters, `retryEnrollment()` and `closePlan` do nothing, and every stream
    /// of `statuses()` delivers the status that `close()` read and then ends.
    public func close() async { core.close() }

    /// Says whether the app still has work for this client in the background, such as a `gateway` plan's media that plays there
    /// (audio or Picture in Picture). Call it with `true` for as long as that lasts and with `false` after; otherwise the bundle
    /// closes this client's loopback listener when the app leaves the foreground. Each client holds its own claim, and `close()`
    /// clears it.
    public func setBackgroundActive(_ active: Bool) { core.setBackgroundActive(active) }

    /// Tells the engine that the network changed in a way the OS does not announce. Call it after the user grants the
    /// Local Network permission, so a Local path the missing permission blocked is tried again. The state is
    /// process-wide, so the call belongs to no client.
    public static func reportNetworkChange() { PlatformObserver.shared.reportNetworkChange() }

    /// The bundle's `LICENSE`, for your app's licenses screen.
    public static var licenseURL: URL { noticeURL("LICENSE") }

    /// The bundle's `THIRD_PARTY_NOTICES.txt`, for your app's licenses screen.
    public static var thirdPartyNoticesURL: URL { noticeURL("THIRD_PARTY_NOTICES.txt") }

    private static func noticeURL(_ name: String) -> URL {
        guard let url = Bundle.module.url(forResource: name, withExtension: nil) else {
            preconditionFailure("the SiloDirect resource bundle holds no \(name)")
        }
        return url
    }
}

/// Everything that touches the C library, behind one lock where state is mutable. The actor only gives the calls an owner.
final class Core: @unchecked Sendable {
    private let handle: UInt
    private let keys: NodeKeyStore
    private let lock = NSLock()
    // Held while a node key is saved, so saves run one at a time; a status read never waits on it (`savedKey` is under `lock`).
    private let keyLock = NSLock()
    // Held for a whole status read (status, key check, filter, publish): reads publish in the order they ran.
    private let readLock = NSLock()
    private var savedKey: Data // under `lock`
    private var closed = false
    private var lastCallID: Int64 = 0
    private let hooks: SiloDirectClient.TestHooks
    let hub = StatusHub()

    // The platform state is process-wide: one observer serves every client.
    private static let platformOnce: Void = {
        PlatformObserver.shared.start { state in
            withMutableCString(state) { silodirect_set_platform($0) }
        }
    }()

    static func startPlatform() { _ = platformOnce }

    init(baseURL: String, deviceID: String, storageKey: String, hooks: SiloDirectClient.TestHooks) throws {
        guard let keys = NodeKeyStore(storageKey: storageKey) else {
            throw SiloDirectError(code: .invalidArgument, detail: "the storage key is 1 to 1024 bytes of UTF-8")
        }
        self.keys = keys
        self.hooks = hooks
        let stored: Data?
        do {
            stored = try keys.load()
        } catch {
            throw SiloDirectError(code: .internal)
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
        hooks.onHandle?(handle)
        savedKey = stored ?? Data()
        do {
            try saveKeyIfChanged()
        } catch {
            // The client is not handed out, so nothing else can close it: it would keep its goroutines and its handle.
            Core.take(silodirect_close(handle))
            throw error
        }
    }

    // MARK: Calls

    // A call that waits blocks its thread until the bundle answers. Swift's shared threads are about one per CPU core, and
    // a blocked one runs no other task, so those calls run on a queue of their own.
    private static let waits = DispatchQueue(label: "silodirect-calls", attributes: .concurrent)

    /// Runs a call that waits, off Swift's shared threads.
    static func waiting<T: Sendable>(_ call: @escaping @Sendable () throws -> T) async throws -> T {
        try await withCheckedThrowingContinuation { continuation in
            waits.async { continuation.resume(with: Result { try call() }) }
        }
    }

    func setCapability(_ document: String) throws { try Core.check(withMutableCString(document) { silodirect_set_capability(handle, $0) }) }
    func refreshCapability(_ document: String) throws { try Core.check(withMutableCString(document) { silodirect_refresh_capability(handle, $0) }) }
    func setConnectionPath(_ path: String) { withMutableCString(path) { silodirect_set_connection_path(handle, $0) } }
    func setLocalRoute(_ active: Bool) { silodirect_set_local_route(handle, active ? 1 : 0) }

    func setTicket(_ enrollID: String, _ ticket: String, _ expiresAtUnixMs: Int64) throws {
        try Core.check(withMutableCString(enrollID) { id in withMutableCString(ticket) { silodirect_set_ticket(handle, id, $0, expiresAtUnixMs) } })
    }

    func enrollFailed(_ enrollID: String, _ code: String) throws {
        try Core.check(withMutableCString(enrollID) { id in withMutableCString(code) { silodirect_enroll_failed(handle, id, $0) } })
        // A node key that another device holds rotates the key, and the next enroll action names the new one: store it, then
        // publish. When the store fails the action stays withheld and the wait thread tries again.
        if code == "direct_node_key_conflict" {
            try? saveKeyIfChanged()
            _ = try? readStatus()
        }
    }

    func noteIntent(_ kind: String) { withMutableCString(kind) { silodirect_note_intent(handle, $0) } }
    func retryEnrollment() { silodirect_retry_enrollment(handle) }
    func setKeepWarm(_ on: Bool) { silodirect_set_keep_warm(handle, on) }

    /// Names a call that `cancel` can end. Each call gets its own, from 1.
    func nextCallID() -> Int64 {
        lock.lock()
        defer { lock.unlock() }
        lastCallID += 1
        return lastCallID
    }

    func setBackgroundActive(_ active: Bool) { silodirect_set_background_active(handle, active) }

    func mediaTransport(_ callID: Int64) throws -> String {
        try Core.result { out in silodirect_media_transport(handle, callID, &out) }
    }

    func awaitPath(_ callID: Int64) throws { try Core.check(silodirect_await_path(handle, callID)) }

    func cancel(_ callID: Int64) { silodirect_cancel(handle, callID) }

    func stagePlan(_ callID: Int64, _ plan: String, _ authorization: String) throws -> String {
        try Core.result { out in
            withMutableCString(plan) { p in withMutableCString(authorization) { a in silodirect_stage_plan(handle, callID, p, a, &out) } }
        }
    }

    /// Decodes a staged plan and makes it live, unless the calling task is cancelled. A staged plan that does not go live is
    /// discarded, so nothing is left staged. There is no suspension point in it.
    func commitPlan(_ staged: String) throws -> PlanRoute {
        let route: PlanRoute
        do {
            route = try Wire.planRoute(from: staged)
        } catch {
            if let stagedHandle = Wire.handle(in: staged) { discardPlan(stagedHandle) }
            throw error
        }
        hooks.beforeCommit?(route.handle)
        if Task.isCancelled {
            discardPlan(route.handle)
            throw CancellationError()
        }
        try activatePlan(route.handle)
        return route
    }

    func activatePlan(_ planHandle: String) throws { try Core.check(withMutableCString(planHandle) { silodirect_activate_plan(handle, $0) }) }
    func discardPlan(_ planHandle: String) { withMutableCString(planHandle) { silodirect_discard_plan(handle, $0) } }
    func closePlan(_ planHandle: String) { withMutableCString(planHandle) { silodirect_close_plan(handle, $0) } }

    func updateAuthorization(_ planHandle: String, _ authorization: String) throws {
        try Core.check(withMutableCString(planHandle) { h in withMutableCString(authorization) { silodirect_update_authorization(handle, h, $0) } })
    }

    func dismissAction(_ actionID: String, _ planID: String) throws {
        try Core.check(withMutableCString(actionID) { id in withMutableCString(planID) { silodirect_dismiss_action(handle, id, $0) } })
    }

    func openProbe(_ callID: Int64, _ sizeBytes: Int64, _ authorization: String) throws -> String {
        try Core.result { out in withMutableCString(authorization) { silodirect_open_probe(handle, callID, sizeBytes, $0, &out) } }
    }
    /// Reads the status, and withholds every `enroll` action while the node key is not stored. The status is read first and the
    /// key after, so a rotation that lands between the two makes the key newer than the status, never the other way: an enroll
    /// action is shown only when the key it names (or a newer one) is stored. A read does no I/O: it compares the key with the
    /// bytes last saved, and the saves happen in `init`, in `enrollFailed` and on the wait thread. A key that is not 32 bytes
    /// (a retired handle holds none) counts as unsaved. Reads are serialized, so a read that was slow cannot publish over a
    /// newer one.
    func readStatus() throws -> Status {
        readLock.lock()
        defer { readLock.unlock() }
        guard let text = Core.take(silodirect_status(handle)) else { throw SiloDirectError(code: .closed) }
        var status = try Wire.decode(Status.self, from: text)
        hooks.afterStatusRead?()
        if !isKeySaved() { status = status.withoutEnroll() }
        hooks.beforePublish?()
        hub.publish(status)
        return status
    }

    func close() {
        lock.lock()
        let first = !closed
        closed = true
        lock.unlock()
        guard first else { return }
        // The streams end with the status as it stands at close.
        _ = try? readStatus()
        Core.take(silodirect_close(handle))
        hub.finish()
    }

    /// One thread waits for changes and publishes each new status; `Status` holds the actions, so a missed wake loses nothing.
    /// Each wake also tries again to store a node key that could not be stored.
    func watch() {
        _ = try? readStatus()
        let thread = Thread { [self] in
            var generation: Int64 = 0
            while !isClosed {
                let err = silodirect_wait_change(handle, hooks.waitTimeoutMs, &generation)
                if let text = Core.take(err) {
                    if (SiloDirectError.native(text) as? SiloDirectError)?.code == .closed { break }
                    Thread.sleep(forTimeInterval: 1) // an unexpected failure must not spin
                    continue
                }
                hooks.onWake?()
                // A wait that times out with no change returns without an error, and the hub drops the status it already holds.
                try? saveKeyIfChanged()
                _ = try? readStatus()
            }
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

    /// The library's node key, nil when it holds none (a retired handle) or one of another size.
    private func currentKey() -> Data? {
        var buffer = [UInt8](repeating: 0, count: 32)
        guard silodirect_node_key(handle, &buffer) == 32 else { return nil }
        return Data(buffer)
    }

    private func isKeySaved() -> Bool {
        guard let key = currentKey() else { return false }
        lock.lock()
        defer { lock.unlock() }
        return key == savedKey
    }

    /// Stores the node key when it differs from the one last stored. Throws `internal` when the store fails.
    private func saveKeyIfChanged() throws {
        keyLock.lock()
        defer { keyLock.unlock() }
        guard let key = currentKey() else { return }
        lock.lock()
        let unchanged = key == savedKey
        lock.unlock()
        if unchanged { return }
        do {
            try (hooks.saveKey ?? keys.save)(key)
        } catch {
            throw SiloDirectError(code: .internal)
        }
        lock.lock()
        savedKey = key
        lock.unlock()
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
        if let text = take(err) { throw SiloDirectError.native(text) }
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
