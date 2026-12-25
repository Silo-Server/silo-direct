import Foundation
import ShunpikeDevice
@_spi(Testing) import SiloDirect
import SiloDirectC
import SwiftUI
import UIKit

// The checks that need the real Keychain: the node key store, and the client that stores its key through it.
//
// They are the package's key store tests, run as an app instead of an XCTest bundle. A test bundle without a host app has no
// application-identifier or keychain-access-groups entitlement, so every Keychain call fails with -34018, and a Swift package
// cannot name a host app. scripts/run-apple-checks.sh builds this executable with simulator entitlements, wraps it as an app,
// runs it on an iOS simulator and reads Documents/key-checks.txt: one line per check, "ok <name>" or "FAIL <name>: <why>".

@main
struct KeyChecksApp: App {
    var body: some Scene {
        WindowGroup {
            Text("Running the key checks").task { await Checks().runAll() }
        }
    }
}

private struct Failure: Error, CustomStringConvertible {
    let description: String
}

private func expect(_ condition: Bool, _ what: @autoclosure () -> String) throws {
    if !condition { throw Failure(description: what()) }
}

private func expectCode(_ code: ErrorCode, _ body: () async throws -> Void) async throws {
    do {
        try await body()
    } catch let error as SiloDirectError {
        try expect(error.code == code, "got the error code \(error.code.rawValue), want \(code.rawValue)")
        return
    }
    throw Failure(description: "no error, want the code \(code.rawValue)")
}

private final class Latest<Value>: @unchecked Sendable {
    private let lock = NSLock()
    private var stored: Value?
    func set(_ value: Value) { lock.lock(); stored = value; lock.unlock() }
    var value: Value? { lock.lock(); defer { lock.unlock() }; return stored }
}

private final class Counter: @unchecked Sendable {
    private let lock = NSLock()
    private var value = 0
    func increment() { lock.lock(); value += 1; lock.unlock() }
    var count: Int { lock.lock(); defer { lock.unlock() }; return value }
}

private final class Collected<Value>: @unchecked Sendable {
    private let lock = NSLock()
    private var items: [Value] = []
    private var done = false
    func add(_ value: Value) { lock.lock(); items.append(value); lock.unlock() }
    func finish() { lock.lock(); done = true; lock.unlock() }
    var all: [Value] { lock.lock(); defer { lock.unlock() }; return items }
    var isFinished: Bool { lock.lock(); defer { lock.unlock() }; return done }
}

/// Polls `condition` for up to `seconds`; the checks wait on observable state, never a fixed sleep.
private func waitFor(_ what: String, seconds: Double = 5, _ condition: () -> Bool) async throws {
    let deadline = Date().addingTimeInterval(seconds)
    while !condition() {
        if Date() > deadline { throw Failure(description: "gave up waiting for \(what)") }
        try await Task.sleep(nanoseconds: 20_000_000)
    }
}

/// Starts a task that records every status of one subscription and whether the stream ended.
private func collect(_ client: SiloDirectClient, into collected: Collected<Status>) -> Task<Void, Never> {
    let stream = client.statuses()
    return Task {
        for await status in stream { collected.add(status) }
        collected.finish()
    }
}

/// A capability document that makes a client ask to enroll: an available host at `media.example.test`.
private func capabilityDocument() -> String {
    let pin = Data(repeating: 0x5a, count: 32).base64EncodedString()
    let hostKey = "nodekey:" + String(repeating: "ab", count: 32)
    return #"{"state":"available","allowed":true,"protocol_revision":"1","coordination_url":"/coordination","tls_pin":"\#(pin)","hosts":[{"host_id":"api","state":"available","node_key":"\#(hostKey)"}]}"#
}

private func enrollAction(in status: Status) -> Enroll? {
    for action in status.actions { if case .enroll(let enroll) = action { return enroll } }
    return nil
}

/// A regular plan, which the library stages and activates with no host and no capability.
private func regularPlan(_ id: String) -> Data {
    Data(#"{"plan_id":"\#(id)","session_id":"session-1","media_transport":"regular","effective_recipe":{"bitrate_kbps":8000}}"#.utf8)
}

/// Whether the library still holds `handle` as a staged plan: activating it works only if it does. This makes the plan live.
private func activates(_ client: UInt, _ handle: String) -> Bool {
    var bytes = Array(handle.utf8CString)
    let error = bytes.withUnsafeMutableBufferPointer { silodirect_activate_plan(client, $0.baseAddress) }
    guard let error else { return true }
    silodirect_free(error)
    return false
}

/// Whether the library holds `route` as a live open: updating the authorization of a live open succeeds, and of any other
/// handle (staged, closed, replaced) is `stale`.
private func isLive(_ client: UInt, _ route: PlanRoute) -> Bool {
    var handle = Array(route.handle.utf8CString)
    var authorization = Array(#"{"bearer":"token"}"#.utf8CString)
    let error = handle.withUnsafeMutableBufferPointer { h in
        authorization.withUnsafeMutableBufferPointer { silodirect_update_authorization(client, h.baseAddress, $0.baseAddress) }
    }
    guard let error else { return true }
    silodirect_free(error)
    return false
}

private func reopenAction(in status: Status) -> ReopenPlans? {
    for action in status.actions { if case .reopenPlans(let reopen) = action { return reopen } }
    return nil
}

/// The app leaves the foreground, as the system tells the platform observer of the package.
private func leaveApp() { NotificationCenter.default.post(name: UIApplication.didEnterBackgroundNotification, object: nil) }

/// The app returns to the foreground.
private func returnToApp() { NotificationCenter.default.post(name: UIApplication.willEnterForegroundNotification, object: nil) }

/// Polls the client's status until `matches` holds, and fails with `what` after `seconds`. Waits on the state, never a fixed sleep.
private func awaitStatus(_ client: SiloDirectClient, _ what: String, seconds: Double = 30, _ matches: (Status) -> Bool) async throws -> Status {
    let deadline = Date().addingTimeInterval(seconds)
    while true {
        let status = try await client.status()
        if matches(status) { return status }
        if Date() > deadline { throw Failure(description: "gave up waiting for \(what); the last status had the path \(status.path.rawValue) and \(status.actions.count) actions") }
        try await Task.sleep(nanoseconds: 100_000_000)
    }
}

/// Opens `plan`, and tries again when the path is not ready at that moment (`plan_not_runnable`). The path of a simulator that shares
/// its network with the mock can drop and come back; an app that is told the plan cannot run waits for a path and opens it again.
private func openWhenRunnable(_ client: SiloDirectClient, _ plan: Data, _ authorization: MediaAuthorization) async throws -> PlanRoute {
    var last: Error = Failure(description: "no attempt was made")
    for _ in 0..<5 {
        do {
            return try await client.openPlan(plan, authorization: authorization)
        } catch let error as SiloDirectError where error.code.rawValue == "plan_not_runnable" {
            last = error
            _ = try await awaitStatus(client, "a direct path after plan_not_runnable") { $0.path == .direct }
        }
    }
    throw last
}

/// The mock server that scripts/run-apple-checks.sh starts with -lab (examples/mockserver): the host side of Direct on this Mac. The
/// script puts its address in Info.plist and trusts its CA in the simulator. The coordination leg runs on a listener of the lab
/// whose certificate a check picks, so a check can leave a device with no path.
private struct Lab {
    let base: URL
    let token: String
    let item: String

    static func fromBundle() -> Lab? {
        func value(_ key: String) -> String? { Bundle.main.object(forInfoDictionaryKey: key) as? String }
        guard let base = value("LabBaseURL").flatMap(URL.init(string:)), let token = value("LabToken"), let item = value("LabItem") else { return nil }
        return Lab(base: base, token: token, item: item)
    }

    var authorization: MediaAuthorization { MediaAuthorization(bearer: token) }
    private var coordinationURL: String { "https://127.0.0.1:\((base.port ?? 8443) + 10)/coordination" }

    func newDevice(_ prefix: String) -> String { prefix + "-" + String(UUID().uuidString.prefix(8)).lowercased() }

    func send(_ path: String, device: String, method: String = "GET", body: [String: Any]? = nil) async throws -> Data {
        var request = URLRequest(url: base.appendingPathComponent(path))
        request.httpMethod = method
        request.timeoutInterval = 30
        request.setValue("Bearer \(token)", forHTTPHeaderField: "Authorization")
        request.setValue(device, forHTTPHeaderField: "X-Silo-Device-Id")
        if let body {
            request.setValue("application/json", forHTTPHeaderField: "Content-Type")
            request.httpBody = try JSONSerialization.data(withJSONObject: body)
        }
        let (data, response) = try await URLSession.shared.data(for: request)
        guard let code = (response as? HTTPURLResponse)?.statusCode, (200...299).contains(code) else {
            throw Failure(description: "\(method) \(path) answered \((response as? HTTPURLResponse)?.statusCode ?? 0)")
        }
        return data
    }

    /// Picks the certificate each lab listener presents: good, wronghost, expired or otherca.
    func setMode(coord: String, signal: String) async throws {
        _ = try await send("/mock/mode", device: "test", method: "POST", body: ["coord": coord, "signal": signal])
    }

    /// The server's playback plan for a start with the direct transport.
    func directPlan(device: String) async throws -> Data {
        let start = try await send("/api/v2/playback/start", device: device, method: "POST", body: ["item_id": item, "media_transport": "direct"])
        guard let object = try JSONSerialization.jsonObject(with: start) as? [String: Any], let plan = object["playback_plan"] else {
            throw Failure(description: "the start answered no playback_plan")
        }
        return try JSONSerialization.data(withJSONObject: plan)
    }

    /// A client that has done what an app does before the engine can register: the capability document (with the coordination leg
    /// on the lab's own listener), the connection path, the intent and the enrollment. `handle` receives the library's handle.
    func enrolledClient(device: String, storageKey: String, path: ConnectionPath, handle: Latest<UInt>) async throws -> SiloDirectClient {
        var hooks = SiloDirectClient.TestHooks()
        hooks.onHandle = { handle.set($0) }
        let client = try await SiloDirectClient(baseURL: base, deviceID: device, storageKey: storageKey, hooks: hooks)
        do {
            guard var document = try JSONSerialization.jsonObject(with: try await send("/api/v2/capabilities/direct-connections", device: device)) as? [String: Any] else {
                throw Failure(description: "the capability document is not an object")
            }
            document["coordination_url"] = coordinationURL
            try await client.setCapability(String(decoding: try JSONSerialization.data(withJSONObject: document), as: UTF8.self))
            await client.setConnectionPath(path)
            await client.noteIntent(.play)
            let status = try await awaitStatus(client, "an enroll action") { enrollAction(in: $0) != nil }
            guard let enroll = enrollAction(in: status) else { throw Failure(description: "no enroll action") }
            let answer = try JSONSerialization.jsonObject(with: try await send("/api/v2/direct-connections/enrollment", device: device, method: "POST",
                                                                                body: ["node_key": enroll.nodeKey, "connection_path": enroll.connectionPath.rawValue])) as? [String: Any]
            // The expiry has milliseconds, which ISO8601DateFormatter does not read by default: drop the fraction.
            guard let ticket = answer?["ticket"] as? String, let text = answer?["expires_at"] as? String,
                  let expires = ISO8601DateFormatter().date(from: text.replacingOccurrences(of: #"\.[0-9]+"#, with: "", options: .regularExpression)) else {
                throw Failure(description: "the enrollment answer has no ticket and expiry")
            }
            try await client.setTicket(enrollID: enroll.enrollID, ticket: ticket, expiresAtUnixMs: Int64(expires.timeIntervalSince1970 * 1000))
            return client
        } catch {
            await client.close()
            throw error
        }
    }
}

/// What `SiloDirectError.native` makes of the C library's error text, as the package's error.
private func nativeError(_ text: String) throws -> SiloDirectError {
    guard let error = SiloDirectError.native(text) as? SiloDirectError else { throw Failure(description: "the text became another kind of error") }
    return error
}

/// The C library's own status JSON for `handle`, nil once the handle is retired.
private func nativeStatus(_ handle: UInt) -> String? {
    guard let text = silodirect_status(handle) else { return nil }
    defer { silodirect_free(text) }
    return String(cString: text)
}

/// Retires `handle` in the C library, as a close from another thread does.
private func closeNative(_ handle: UInt) {
    if let error = silodirect_close(handle) { silodirect_free(error) }
}

/// Whether the C library still holds an open client under `handle`.
private func isOpen(_ handle: UInt) -> Bool {
    guard let text = silodirect_status(handle) else { return false }
    silodirect_free(text)
    return true
}

private final class Checks {
    private var lines: [String] = []
    private let base = URL(string: "https://media.example.test")!

    private func name() -> String { "check-" + UUID().uuidString }

    private func check(_ title: String, _ body: () async throws -> Void) async {
        do {
            try await body()
            lines.append("ok \(title)")
        } catch {
            lines.append("FAIL \(title): \(error)")
        }
    }

    /// A check that needs the lab. However it ends, the lab's certificates are good again and the app is in the foreground.
    private func labCheck(_ title: String, _ body: (Lab) async throws -> Void) async {
        await check(title) {
            guard let lab = Lab.fromBundle() else {
                throw Failure(description: "the lab is not configured: Info.plist has no LabBaseURL, LabToken and LabItem")
            }
            do {
                try await body(lab)
            } catch {
                returnToApp()
                try? await lab.setMode(coord: "good", signal: "good")
                throw error
            }
            returnToApp()
            try? await lab.setMode(coord: "good", signal: "good")
        }
    }

    func runAll() async {
        await check("a store finds nothing before the first save") {
            let store = try unwrap(NodeKeyStore(storageKey: name()))
            try expect(try store.load() == nil, "load returned a key before any save")
        }
        await check("save then load returns the key, and a save replaces it") {
            let name = name()
            let store = try unwrap(NodeKeyStore(storageKey: name))
            let first = Data(repeating: 1, count: 32)
            let second = Data(repeating: 2, count: 32)
            try store.save(first)
            try expect(try store.load() == first, "load did not return the first key")
            try store.save(second)
            try expect(try store.load() == second, "load did not return the replacement")
            try expect(try unwrap(NodeKeyStore(storageKey: name)).load() == second, "a second store with the same name did not find the key")
        }
        await check("another name never shares a key") {
            let a = try unwrap(NodeKeyStore(storageKey: name()))
            let b = try unwrap(NodeKeyStore(storageKey: name()))
            try a.save(Data(repeating: 3, count: 32))
            try expect(try b.load() == nil, "a store read another store's key")
        }
        await check("the storage key is 1 to 1024 bytes of UTF-8") {
            try expect(NodeKeyStore(storageKey: "") == nil, "accepted an empty storage key")
            try expect(NodeKeyStore(storageKey: String(repeating: "a", count: 1025)) == nil, "accepted 1025 bytes")
            try expect(NodeKeyStore(storageKey: String(repeating: "a", count: 1024)) != nil, "refused 1024 bytes")
            // The bound counts bytes, not characters: 513 two-byte characters are 1026 bytes.
            try expect(NodeKeyStore(storageKey: String(repeating: "é", count: 513)) == nil, "counted characters, not bytes")
        }
        await check("a client with no capability advises regular and lists no action") {
            let client = try await SiloDirectClient(baseURL: base, deviceID: "test-device", storageKey: name())
            let status = try await client.status()
            try expect(status.advice == .regular, "advice is \(status.advice.rawValue)")
            try expect(status.actions.isEmpty, "the client lists \(status.actions.count) actions")
            await client.close()
            await client.close()
        }
        await check("the client stores its node key and the next client keeps it") {
            let name = name()
            let first = try await SiloDirectClient(baseURL: base, deviceID: "test-device", storageKey: name)
            let stored = try unwrap(NodeKeyStore(storageKey: name)).load()
            try expect(stored?.count == 32, "no 32-byte key stored after the client started")
            await first.close()
            let second = try await SiloDirectClient(baseURL: base, deviceID: "test-device", storageKey: name)
            try expect(try unwrap(NodeKeyStore(storageKey: name)).load() == stored, "the next client changed the stored key")
            await second.close()
        }
        await check("an invalid storage key is invalid_argument") {
            try await expectCode(.invalidArgument) { _ = try await SiloDirectClient(baseURL: base, deviceID: "test-device", storageKey: "") }
        }
        await check("a base URL with a scheme other than http or https is invalid_argument") {
            let ftp = URL(string: "ftp://media.example.test")!
            try await expectCode(.invalidArgument) { _ = try await SiloDirectClient(baseURL: ftp, deviceID: "test-device", storageKey: name()) }
        }
        await check("an enroll ID that no action carries is stale") {
            let client = try await SiloDirectClient(baseURL: base, deviceID: "test-device", storageKey: name())
            do {
                try await expectCode(.stale) { try await client.setTicket(enrollID: "no-such-enroll", ticket: "ticket", expiresAtUnixMs: 4_102_444_800_000) }
            } catch {
                await client.close()
                throw error
            }
            await client.close()
        }
        await check("a client whose first key save fails is closed, not left running") {
            let healthyHandle = Latest<UInt>()
            var healthyHooks = SiloDirectClient.TestHooks()
            healthyHooks.onHandle = { healthyHandle.set($0) }
            let healthy = try await SiloDirectClient(baseURL: base, deviceID: "test-device", storageKey: name(), hooks: healthyHooks)
            try expect(isOpen(try unwrap(healthyHandle.value)), "the control: a started client's handle is not open")
            await healthy.close()
            let failedHandle = Latest<UInt>()
            var failingHooks = SiloDirectClient.TestHooks()
            failingHooks.onHandle = { failedHandle.set($0) }
            failingHooks.saveKey = { _ in throw Failure(description: "a check refused the save") }
            try await expectCode(.internal) { _ = try await SiloDirectClient(baseURL: base, deviceID: "test-device", storageKey: name(), hooks: failingHooks) }
            let failed = try unwrap(failedHandle.value)
            try expect(failed != 0, "no client was created before the save failed")
            try expect(!isOpen(failed), "the client whose constructor threw is still open")
        }
        await check("a status with a value this package has no name for still decodes") {
            let text = #"{"generation":3,"engine":"active","path":"quantum","advice":"regular","advice_reason":"ticket_rejected","facts":["udp_slow","mystery"],"low_power":false,"actions":[]}"#
            let status = try JSONDecoder().decode(Status.self, from: Data(text.utf8))
            try expect(status.engine == .active, "the engine is \(status.engine.rawValue)")
            try expect(status.path == PathLabel(rawValue: "quantum"), "the path is \(status.path.rawValue)")
            try expect(status.advice == .regular, "the advice is \(status.advice.rawValue)")
            try expect(status.adviceReason == AdviceReason(rawValue: "ticket_rejected"), "the reason is \(status.adviceReason.rawValue)")
            try expect(status.facts == [.udpSlow, Fact(rawValue: "mystery")], "the facts are \(status.facts.map(\.rawValue))")
        }
        await check("a status whose advice is not a media transport does not decode") {
            let text = #"{"generation":3,"engine":"active","path":"direct","advice":"sideways","advice_reason":"","facts":[],"low_power":false,"actions":[]}"#
            try expect((try? JSONDecoder().decode(Status.self, from: Data(text.utf8))) == nil, "an unknown advice decoded")
        }
        await check("each action decodes to a struct that carries the fields the contract names") {
            let text = #"""
            {"generation":4,"engine":"active","path":"direct","advice":"direct","advice_reason":"","facts":[],"low_power":false,"actions":[
            {"id":"a1","generation":4,"type":"enroll","enroll_id":"e1","reason":"key_rotated","node_key":"nodekey:aa","connection_path":"direct_only"},
            {"id":"a2","generation":4,"type":"refresh_capability","operation":"register","status":401},
            {"id":"a3","generation":4,"type":"replan","plan_id":"p1","media_transport":"regular","require_http11":true,"reason":"udp_slow"},
            {"id":"a4","generation":4,"type":"stop_direct_only","plan_id":"p2","reason":"path_lost"},
            {"id":"a6","generation":4,"type":"reopen_plans","plan_ids":["p1","p2"]},
            {"id":"a7","generation":4,"type":"teleport","beam":"x"}]}
            """#
            let actions = try JSONDecoder().decode(Status.self, from: Data(text.utf8)).actions
            try expect(actions.count == 6, "decoded \(actions.count) actions, want 6")
            try expect(actions.map(\.id) == ["a1", "a2", "a3", "a4", "a6", "a7"], "the ids are \(actions.map(\.id))")
            guard case .enroll(let enroll) = actions[0] else { throw Failure(description: "the first action is \(actions[0])") }
            try expect(enroll.enrollID == "e1" && enroll.nodeKey == "nodekey:aa" && enroll.connectionPath == .directOnly && enroll.reason == "key_rotated", "enroll is \(enroll)")
            guard case .refreshCapability(let refresh) = actions[1] else { throw Failure(description: "the second action is \(actions[1])") }
            try expect(refresh.operation == "register" && refresh.status == 401, "refresh is \(refresh)")
            guard case .replan(let replan) = actions[2] else { throw Failure(description: "the third action is \(actions[2])") }
            try expect(replan.planID == "p1" && replan.mediaTransport == .regular && replan.requireHTTP11 && replan.reason == .udpSlow, "replan is \(replan)")
            guard case .stopDirectOnly(let stop) = actions[3] else { throw Failure(description: "the fourth action is \(actions[3])") }
            try expect(stop.planID == "p2" && stop.reason == FailureReason(rawValue: "path_lost"), "stop is \(stop)")
            guard case .reopenPlans(let reopen) = actions[4] else { throw Failure(description: "the fifth action is \(actions[4])") }
            try expect(reopen.planIDs == ["p1", "p2"], "reopen is \(reopen)")
            guard case .unknown(let unknown) = actions[5] else { throw Failure(description: "the sixth action is \(actions[5])") }
            try expect(unknown.type == "teleport", "unknown is \(unknown)")
        }
        await check("an action with a closed value this package has no name for does not decode") {
            let replan = #"{"generation":1,"engine":"active","path":"direct","advice":"direct","advice_reason":"","facts":[],"low_power":false,"actions":[{"id":"a","generation":1,"type":"replan","plan_id":"p","media_transport":"sideways","require_http11":false,"reason":"x"}]}"#
            try expect((try? JSONDecoder().decode(Status.self, from: Data(replan.utf8))) == nil, "a replan with an unknown transport decoded")
        }
        await check("a native error of a known code keeps its detail") {
            let error = try nativeError(#"{"code":"invalid_argument","detail":"the base URL is an http or https URL"}"#)
            try expect(error.code == .invalidArgument, "got the code \(error.code.rawValue)")
            try expect(error.detail == "the base URL is an http or https URL", "got the detail \(error.detail ?? "nil")")
            let closed = try nativeError(#"{"code":"closed"}"#)
            try expect(closed.code == .closed && closed.detail == nil, "a code with no detail became \(closed)")
        }
        await check("a native error of an unknown code keeps the code and drops the detail") {
            let error = try nativeError(#"{"code":"ticket_rejected","detail":"GET https://media.example.test/stream?st=SECRET failed"}"#)
            try expect(error.code == ErrorCode(rawValue: "ticket_rejected"), "got the code \(error.code.rawValue)")
            try expect(error.detail == nil, "the detail survived: \(error.detail ?? "nil")")
            try expect(!"\(error)".contains("SECRET") && !"\(error)".contains("media.example.test"), "the description names the URL: \(error)")
        }
        await check("native error text that is not the error JSON is internal with no detail") {
            let longCode = String(repeating: "a", count: 65)
            let texts = [
                "closed", "invalid_argument: https://media.example.test/?token=SECRET", "{", "[]", #"{"detail":"https://media.example.test"}"#,
                #"{"code":"Has Space","detail":"https://media.example.test"}"#, #"{"code":"","detail":"https://media.example.test"}"#,
                #"{"code":"\#(longCode)","detail":"https://media.example.test"}"#, #"{"code":"é","detail":"https://media.example.test"}"#,
                #"{"code":7,"detail":"https://media.example.test"}"#,
            ]
            for text in texts {
                let error = try nativeError(text)
                try expect(error.code == .internal && error.detail == nil, "\(text) became \(error)")
            }
        }
        await check("a cancelled native error is Swift's CancellationError") {
            try expect(SiloDirectError.native(#"{"code":"cancelled"}"#) is CancellationError, "cancelled became another error")
        }
        await check("the status stream yields a change, not each timed-out wait") {
            var hooks = SiloDirectClient.TestHooks()
            hooks.waitTimeoutMs = 200
            let client = try await SiloDirectClient(baseURL: base, deviceID: "test-device", storageKey: name(), hooks: hooks)
            let seen = Counter()
            let collector = Task { for await _ in client.statuses() { seen.increment() } }
            // About seven waits time out in this time; none changes the status.
            try await Task.sleep(nanoseconds: 1_500_000_000)
            await client.close()
            await collector.value
            try expect(seen.count == 1, "the stream yielded \(seen.count) statuses, want the first one only")
        }
        await check("a subscriber that starts after another ended gets the current status first") {
            var hooks = SiloDirectClient.TestHooks()
            hooks.waitTimeoutMs = 200
            let client = try await SiloDirectClient(baseURL: base, deviceID: "test-device", storageKey: name(), hooks: hooks)
            let first = Collected<Status>()
            let firstTask = collect(client, into: first)
            do {
                try await waitFor("the first subscriber's current status") { !first.all.isEmpty }
            } catch {
                firstTask.cancel()
                await client.close()
                throw error
            }
            firstTask.cancel()
            await firstTask.value
            let second = Collected<Status>()
            let secondTask = collect(client, into: second)
            do {
                try await waitFor("the second subscriber's current status") { !second.all.isEmpty }
            } catch {
                secondTask.cancel()
                await client.close()
                throw error
            }
            await client.close()
            await secondTask.value
            try expect(second.isFinished, "the second subscriber's stream did not end at close")
        }
        await check("two subscribers each get the current status, then the next; cancelling one leaves the other; close ends both") {
            var hooks = SiloDirectClient.TestHooks()
            hooks.waitTimeoutMs = 200
            let client = try await SiloDirectClient(baseURL: base, deviceID: "test-device", storageKey: name(), hooks: hooks)
            let a = Collected<Status>(), b = Collected<Status>(), c = Collected<Status>()
            let taskA = collect(client, into: a), taskB = collect(client, into: b), taskC = collect(client, into: c)
            func finish() async {
                await client.close()
                await taskA.value
                await taskB.value
                await taskC.value
            }
            do {
                try await waitFor("the current status in each stream") { !a.all.isEmpty && !b.all.isEmpty && !c.all.isEmpty }
                taskC.cancel()
                await taskC.value
                let before = try unwrap(a.all.last).generation
                try await client.setCapability(capabilityDocument())
                await client.noteIntent(.play)
                try await waitFor("the next status in the two streams that remain") {
                    (a.all.last?.generation ?? 0) > before && (b.all.last?.generation ?? 0) > before
                }
            } catch {
                await finish()
                throw error
            }
            await finish()
            try expect(a.isFinished && b.isFinished, "a stream did not end at close")
        }
        await check("a node key that cannot be saved keeps its enroll action out of every status until a save works") {
            let saves = Collected<Data>()
            let failing = Latest<Bool>()
            var hooks = SiloDirectClient.TestHooks()
            hooks.waitTimeoutMs = 100
            hooks.saveKey = { key in
                if failing.value == true { throw Failure(description: "a check refused the save") }
                saves.add(key)
            }
            let client = try await SiloDirectClient(baseURL: base, deviceID: "test-device", storageKey: name(), hooks: hooks)
            let seen = Collected<Status>()
            let task = collect(client, into: seen)
            func finish() async { await client.close(); await task.value }
            do {
                try await client.setCapability(capabilityDocument())
                await client.setConnectionPath(.automatic)
                await client.noteIntent(.play)
                var enroll: Enroll?
                try await waitFor("the first enroll action") {
                    enroll = seen.all.lazy.compactMap(enrollAction(in:)).first
                    return enroll != nil
                }
                let first = try unwrap(enroll)
                try expect(first.reason == "missing", "the first enroll reason is \(first.reason)")
                // A save that fails, then a rotation: the new key is not stored, so no status may offer it.
                failing.set(true)
                try await client.enrollFailed(enrollID: first.enrollID, code: "direct_node_key_conflict")
                try await Task.sleep(nanoseconds: 700_000_000)
                for _ in 0..<5 {
                    let status = try await client.status()
                    try expect(enrollAction(in: status) == nil, "a status offered an enroll while its node key was unsaved: \(status.actions)")
                    // The status without its enroll actions still carries the fields the library read.
                    try expect(status.offered, "the status without its enroll actions lost offered")
                }
                try expect(!seen.all.contains { enrollAction(in: $0)?.reason == "key_rotated" }, "the stream offered the rotated key's enroll before the save")
                failing.set(false)
                var rotated: Enroll?
                try await waitFor("the enroll action of the rotated key") {
                    rotated = seen.all.lazy.compactMap(enrollAction(in:)).first { $0.reason == "key_rotated" }
                    return rotated != nil
                }
                let second = try unwrap(rotated)
                try expect(second.nodeKey != first.nodeKey, "the rotated key is the old key")
                try expect(saves.all.count == 2 && saves.all[0] != saves.all[1], "the saves are \(saves.all.count), want the first key and the rotated key")
            } catch {
                await finish()
                throw error
            }
            await finish()
        }
        await check("a status read that finds the library closed after the status shows no enroll action") {
            let handle = Latest<UInt>()
            let armed = Latest<Bool>()
            var hooks = SiloDirectClient.TestHooks()
            hooks.waitTimeoutMs = 10_000
            hooks.onHandle = { handle.set($0) }
            // Only the check's own read closes the library: the wait thread reads too.
            hooks.afterStatusRead = {
                guard Thread.current.name != "silodirect-wait", armed.value == true else { return }
                armed.set(false)
                closeNative(handle.value ?? 0)
            }
            let client = try await SiloDirectClient(baseURL: base, deviceID: "test-device", storageKey: name(), hooks: hooks)
            do {
                try await client.setCapability(capabilityDocument())
                await client.setConnectionPath(.automatic)
                await client.noteIntent(.play)
                let before = try await client.status()
                try expect(enrollAction(in: before) != nil, "the control: no enroll action in \(before.actions)")
                armed.set(true)
                let read = try await client.status()
                try expect(enrollAction(in: read) == nil, "a status offered an enroll after the library closed: \(read.actions)")
            } catch {
                await client.close()
                throw error
            }
            await client.close()
        }
        await check("a read held before it publishes cannot publish over a newer one") {
            let saves = Collected<Data>()
            let failing = Latest<Bool>()
            let holdNext = Latest<Bool>()
            let held = Latest<Bool>()
            let release = DispatchSemaphore(value: 0)
            let parkWake = Latest<Bool>()
            let parked = Latest<Bool>()
            let wake = DispatchSemaphore(value: 0)
            var hooks = SiloDirectClient.TestHooks()
            hooks.waitTimeoutMs = 100
            hooks.saveKey = { key in
                if failing.value == true { throw Failure(description: "a check refused the save") }
                saves.add(key)
            }
            // The wait thread parks at its next wake, before it saves or reads. While it is parked it cannot fail a save and queue
            // behind the held read, so the save that follows the hold is the one that stores the rotated key.
            hooks.onWake = {
                guard parkWake.value == true else { return }
                parkWake.set(false)
                parked.set(true)
                wake.wait()
            }
            // Only the reads the check makes are held: the wait thread's reads are the ones it races against.
            hooks.beforePublish = {
                guard Thread.current.name != "silodirect-wait", holdNext.value == true else { return }
                holdNext.set(false)
                held.set(true)
                release.wait()
            }
            let client = try await SiloDirectClient(baseURL: base, deviceID: "test-device", storageKey: name(), hooks: hooks)
            let seen = Collected<Status>()
            let task = collect(client, into: seen)
            func finish() async { release.signal(); wake.signal(); await client.close(); await task.value }
            do {
                try await client.setCapability(capabilityDocument())
                await client.setConnectionPath(.automatic)
                await client.noteIntent(.play)
                var enroll: Enroll?
                try await waitFor("the first enroll action") {
                    enroll = seen.all.lazy.compactMap(enrollAction(in:)).first
                    return enroll != nil
                }
                failing.set(true)
                try await client.enrollFailed(enrollID: try unwrap(enroll).enrollID, code: "direct_node_key_conflict")
                parkWake.set(true)
                try await waitFor("the wait thread to park at its wake") { parked.value == true }
                // This read finds the rotated key unsaved and is held with its status, which has no enroll action.
                holdNext.set(true)
                let reader = Task.detached { try await client.status() }
                try await waitFor("the read to be held") { held.value == true }
                // The saves work again, and the wait thread goes on: it saves the rotated key, then queues behind the held read.
                failing.set(false)
                wake.signal()
                try await waitFor("the wait thread to save the rotated key") { saves.all.count == 2 }
                release.signal()
                let status = try await reader.value
                try expect(enrollAction(in: status) == nil, "the held read saw an enroll action: \(status.actions)")
                try await waitFor("the rotated key's enroll action") { seen.all.contains { enrollAction(in: $0)?.reason == "key_rotated" } }
                let last = try unwrap(seen.all.last)
                try expect(enrollAction(in: last)?.reason == "key_rotated", "the stream ends on a status without the rotated key's enroll action: \(last.actions)")
            } catch {
                await finish()
                throw error
            }
            await finish()
        }
        await check("after close the stream ends with the last status the app read, and calls answer closed") {
            var hooks = SiloDirectClient.TestHooks()
            hooks.waitTimeoutMs = 10_000
            let client = try await SiloDirectClient(baseURL: base, deviceID: "test-device", storageKey: name(), hooks: hooks)
            let seen = Collected<Status>()
            let task = collect(client, into: seen)
            do {
                try await waitFor("the current status") { !seen.all.isEmpty }
                try await client.setCapability(capabilityDocument())
                await client.noteIntent(.play)
                let last = try await client.status()
                await client.close()
                await task.value
                try expect(seen.isFinished, "the stream did not end at close")
                let ended = try unwrap(seen.all.last).generation
                try expect(ended >= last.generation, "the stream ended at generation \(ended), the app last read \(last.generation)")
            } catch {
                await client.close()
                await task.value
                throw error
            }
            await client.setConnectionPath(.directOnly)
            await client.setLocalRoute(true)
            await client.noteIntent(.detail)
            await client.setBackgroundActive(true)
            await client.retryEnrollment()
            await client.setKeepWarm(true)
            await client.close()
            try await expectCode(.closed) { _ = try await client.status() }
            try await expectCode(.closed) { try await client.setCapability(capabilityDocument()) }
            try await expectCode(.closed) { try await client.refreshCapability(capabilityDocument()) }
            try await expectCode(.closed) { try await client.setTicket(enrollID: "e", ticket: "t", expiresAtUnixMs: 4_102_444_800_000) }
            try await expectCode(.closed) { try await client.enrollFailed(enrollID: "e", code: "x") }
            try await expectCode(.closed) { _ = try await client.openPlan(Data("{}".utf8), authorization: MediaAuthorization(bearer: "token")) }
            try await expectCode(.closed) { _ = try await client.openProbe(sizeBytes: 1, authorization: MediaAuthorization(bearer: "token")) }
        }
        await check("the status at close is read from the library, not taken from what the stream last delivered") {
            let handle = Latest<UInt>()
            let holding = Latest<Bool>()
            let wake = DispatchSemaphore(value: 0)
            var hooks = SiloDirectClient.TestHooks()
            hooks.waitTimeoutMs = 10_000
            hooks.onHandle = { handle.set($0) }
            // The wait thread is held before it reads, so the stream lags behind the library when the check closes the client.
            hooks.onWake = {
                guard holding.value == true else { return }
                wake.wait()
            }
            let client = try await SiloDirectClient(baseURL: base, deviceID: "test-device", storageKey: name(), hooks: hooks)
            let seen = Collected<Status>()
            let task = collect(client, into: seen)
            do {
                try await waitFor("the current status") { !seen.all.isEmpty }
                let delivered = try unwrap(seen.all.last).generation
                holding.set(true)
                try await client.setCapability(capabilityDocument())
                await client.setConnectionPath(.automatic)
                await client.noteIntent(.play)
                guard let text = nativeStatus(try unwrap(handle.value)) else { throw Failure(description: "the library holds no status") }
                let live = try JSONDecoder().decode(Status.self, from: Data(text.utf8)).generation
                try expect(live > delivered, "the control: the library is at generation \(live), the stream at \(delivered)")
                await client.close()
                await task.value
                let ended = try unwrap(seen.all.last).generation
                try expect(ended >= live, "the stream ended at generation \(ended), the library was at \(live) at close")
            } catch {
                wake.signal()
                await client.close()
                await task.value
                throw error
            }
            wake.signal()
        }
        await check("an open that is cancelled leaves the plan that plays") {
            let handle = Latest<UInt>()
            var hooks = SiloDirectClient.TestHooks()
            hooks.onHandle = { handle.set($0) }
            let client = try await SiloDirectClient(baseURL: base, deviceID: "test-device", storageKey: name(), hooks: hooks)
            let authorization = MediaAuthorization(bearer: "token")
            do {
                let native = try unwrap(handle.value)
                let playing = try await client.openPlan(regularPlan("plan:a"), authorization: authorization)
                try expect(isLive(native, playing), "the control: the opened plan is not live")
                // The task is cancelled before it asks for the open, the case where no wait can end the call.
                let attempt = Task { () -> PlanRoute in
                    while !Task.isCancelled { await Task.yield() }
                    return try await client.openPlan(regularPlan("plan:b"), authorization: authorization)
                }
                attempt.cancel()
                do {
                    _ = try await attempt.value
                    throw Failure(description: "the cancelled open returned a route")
                } catch is CancellationError {}
                try expect(isLive(native, playing), "the cancelled open replaced the plan that plays")
            } catch {
                await client.close()
                throw error
            }
            await client.close()
        }
        await check("an open that is cancelled after it is staged, before it goes live, leaves the plan that plays") {
            let handle = Latest<UInt>()
            let armed = Latest<Bool>()
            let stagedHandle = Latest<String>()
            var hooks = SiloDirectClient.TestHooks()
            hooks.onHandle = { handle.set($0) }
            // Once armed, the task cancels itself at the last point before the check that decides whether the staged plan goes live.
            hooks.beforeCommit = { staged in
                guard armed.value == true else { return }
                stagedHandle.set(staged)
                withUnsafeCurrentTask { $0?.cancel() }
            }
            let client = try await SiloDirectClient(baseURL: base, deviceID: "test-device", storageKey: name(), hooks: hooks)
            let authorization = MediaAuthorization(bearer: "token")
            do {
                let native = try unwrap(handle.value)
                let playing = try await client.openPlan(regularPlan("plan:a"), authorization: authorization)
                try expect(isLive(native, playing), "the control: the opened plan is not live")
                armed.set(true)
                let attempt = Task { try await client.openPlan(regularPlan("plan:b"), authorization: authorization) }
                do {
                    _ = try await attempt.value
                    throw Failure(description: "the open that cancelled itself returned a route")
                } catch is CancellationError {}
                try expect(isLive(native, playing), "the cancelled open replaced the plan that plays")
                try expect(!activates(native, try unwrap(stagedHandle.value)), "the cancelled open left its plan staged")
                try expect(isLive(native, playing), "the plan that plays stopped when the discarded plan was activated")
            } catch {
                await client.close()
                throw error
            }
            await client.close()
        }
        await check("an action that no status lists is stale to dismiss, with or without a plan ID") {
            let client = try await SiloDirectClient(baseURL: base, deviceID: "test-device", storageKey: name())
            do {
                try await expectCode(.stale) { try await client.dismissAction("no-such-action") }
                try await expectCode(.stale) { try await client.dismissAction("no-such-action", planID: "plan:a") }
            } catch {
                await client.close()
                throw error
            }
            await client.close()
        }
        await check("a strict client with no capability is told to stop, an automatic one is not, and a closed one throws closed") {
            let client = try await SiloDirectClient(baseURL: base, deviceID: "test-device", storageKey: name())
            do {
                await client.setConnectionPath(.directOnly)
                let strict = try await client.mediaTransport()
                try expect(strict.stop && strict.mediaTransport == .regular && strict.reason == .capabilityUnavailable, "the strict advice is \(strict)")
                await client.setConnectionPath(.automatic)
                let automatic = try await client.mediaTransport()
                try expect(!automatic.stop && automatic.mediaTransport == .regular, "the automatic advice is \(automatic)")
            } catch {
                await client.close()
                throw error
            }
            await client.close()
            try await expectCode(.closed) { _ = try await client.mediaTransport() }
        }
        await check("cancelling the task of a strict wait ends it with CancellationError") {
            let client = try await SiloDirectClient(baseURL: base, deviceID: "test-device", storageKey: name())
            do {
                try await client.setCapability(capabilityDocument())
                await client.setConnectionPath(.directOnly)
                await client.noteIntent(.play)
                // The device never enrolls, so the strict start waits for its budget unless the cancellation ends it.
                let started = Date()
                let waiting = Task { try await client.mediaTransport() }
                try await Task.sleep(nanoseconds: 300_000_000)
                waiting.cancel()
                do {
                    _ = try await waiting.value
                    throw Failure(description: "the cancelled wait returned advice")
                } catch is CancellationError {}
                try expect(Date().timeIntervalSince(started) < 5, "the cancelled wait took \(Date().timeIntervalSince(started)) s")
            } catch {
                await client.close()
                throw error
            }
            await client.close()
        }
        await check("a strict wait that is still waiting ends with closed when the client closes") {
            let client = try await SiloDirectClient(baseURL: base, deviceID: "test-device", storageKey: name())
            do {
                try await client.setCapability(capabilityDocument())
                await client.setConnectionPath(.directOnly)
                await client.noteIntent(.play)
            } catch {
                await client.close()
                throw error
            }
            // The device never enrolls, so the strict start waits for its budget unless the close ends it.
            let started = Date()
            let waiting = Task { try await client.mediaTransport() }
            try await Task.sleep(nanoseconds: 300_000_000)
            await client.close()
            do {
                _ = try await waiting.value
                throw Failure(description: "the wait returned advice at close")
            } catch let error as SiloDirectError {
                try expect(error.code == .closed, "the wait ended with \(error.code.rawValue)")
            }
            try expect(Date().timeIntervalSince(started) < 5, "the wait took \(Date().timeIntervalSince(started)) s to end after close")
        }
        await check("a media authorization prints and reflects as redacted") {
            let authorization = MediaAuthorization(bearer: "SECRET-BEARER", streamHeaders: ["X-Token": "SECRET-HEADER"])
            var dumped = ""
            dump(authorization, to: &dumped)
            let texts = ["\(authorization)", String(describing: authorization), String(reflecting: authorization), authorization.debugDescription, dumped]
            for text in texts { try expect(!text.contains("SECRET"), "a text of the authorization holds a secret: \(text)") }
            try expect(authorization.description == "MediaAuthorization([redacted])", "the description is \(authorization.description)")
            try expect(Mirror(reflecting: authorization).children.isEmpty, "the mirror shows \(Mirror(reflecting: authorization).children.count) fields")
        }
        await check("a plan route and a probe route print and reflect with no URL") {
            let plan = Data(#"{"stream":{"url":"http://127.0.0.1:1/SECRET-PATH"}}"#.utf8)
            let route = PlanRoute(plan: plan, planID: "plan:a", executor: .gateway, mediaTransport: .direct, requireHTTP11: false, handle: "1:plan:a")
            let probe = ProbeRoute(url: URL(string: "http://127.0.0.1:2/SECRET-PROBE")!)
            for value in [route as Any, probe as Any] {
                var dumped = ""
                dump(value, to: &dumped)
                let texts = ["\(value)", String(describing: value), String(reflecting: value), dumped]
                for text in texts { try expect(!text.contains("SECRET") && !text.contains("127.0.0.1"), "a text of a route holds its URL: \(text)") }
            }
        }
        await check("an advice with no reason has a nil reason, and a regular advice names it") {
            let direct = try JSONDecoder().decode(TransportAdvice.self, from: Data(#"{"media_transport":"direct","stop":false}"#.utf8))
            try expect(direct.reason == nil, "the direct advice reason is \(String(describing: direct.reason))")
            let regular = try JSONDecoder().decode(TransportAdvice.self, from: Data(#"{"media_transport":"regular","reason":"udp_slow","stop":false}"#.utf8))
            try expect(regular.reason == .udpSlow, "the regular advice reason is \(String(describing: regular.reason))")
        }
        await check("an authorization update reaches a live open, is stale for a closed one and invalid when it is not an authorization") {
            let client = try await SiloDirectClient(baseURL: base, deviceID: "test-device", storageKey: name())
            let authorization = MediaAuthorization(bearer: "token")
            do {
                let route = try await client.openPlan(regularPlan("plan:a"), authorization: authorization)
                try await client.updateAuthorization(route, MediaAuthorization(bearer: "refreshed"))
                try await expectCode(.invalidArgument) { try await client.updateAuthorization(route, MediaAuthorization(bearer: "")) }
                await client.closePlan(route)
                try await expectCode(.stale) { try await client.updateAuthorization(route, authorization) }
            } catch {
                await client.close()
                throw error
            }
            await client.close()
        }
        await check("each client holds its own background claim, and closing one leaves the other working") {
            let first = try await SiloDirectClient(baseURL: base, deviceID: "test-device", storageKey: name())
            let second = try await SiloDirectClient(baseURL: base, deviceID: "test-device", storageKey: name())
            do {
                await first.setBackgroundActive(true)
                await second.setBackgroundActive(true)
                await first.close()
                // The first client's claim ended with it: a claim after close does nothing, and the second client still answers.
                await first.setBackgroundActive(true)
                _ = try await second.status()
                await second.setBackgroundActive(false)
            } catch {
                await first.close()
                await second.close()
                throw error
            }
            await second.close()
        }
        await labCheck("a strict client with no path is told to stop, and a strict client with a path is told direct") { lab in
            // The control: a strict client that has a path gets the direct transport, so the stop below comes from the missing path.
            let withHandle = Latest<UInt>()
            let withPath = try await lab.enrolledClient(device: lab.newDevice("strict-path"), storageKey: name(), path: .directOnly, handle: withHandle)
            do {
                _ = try await awaitStatus(withPath, "a direct path") { $0.path == .direct }
                let advice = try await withPath.mediaTransport()
                try expect(!advice.stop && advice.mediaTransport == .direct, "the advice with a path is \(advice)")
            } catch {
                await withPath.close()
                throw error
            }
            await withPath.close()
            // The coordination leg presents an expired certificate, so the device never registers and never has a path.
            try await lab.setMode(coord: "expired", signal: "good")
            let withoutHandle = Latest<UInt>()
            let without = try await lab.enrolledClient(device: lab.newDevice("strict-nopath"), storageKey: name(), path: .directOnly, handle: withoutHandle)
            do {
                let advice = try await without.mediaTransport()
                try expect(advice.stop && advice.mediaTransport == .regular, "the advice with no path is \(advice)")
            } catch {
                await without.close()
                throw error
            }
            await without.close()
        }
        await labCheck("a reopen that waits for the path ends with CancellationError when its task is cancelled, and opens once the path is back") { lab in
            let handle = Latest<UInt>()
            let device = lab.newDevice("reopen")
            let client = try await lab.enrolledClient(device: device, storageKey: name(), path: .automatic, handle: handle)
            var step = "the enrollment"
            do {
                let native = try unwrap(handle.value)
                step = "the first direct path"
                _ = try await awaitStatus(client, "a direct path") { $0.path == .direct }
                let plan = try await lab.directPlan(device: device)
                step = "the first open"
                let route = try await openWhenRunnable(client, plan, lab.authorization)
                try expect(route.executor == .gateway && isLive(native, route), "the control: the opened plan is not a live gateway route")
                // The app leaves: the client closes its gateway and lists the route to reopen when the app returns. The return
                // finds no path, because the coordination leg presents an expired certificate.
                step = "the app leaving"
                leaveApp()
                try await waitFor("the route to end when the app leaves") { !isLive(native, route) }
                try await lab.setMode(coord: "expired", signal: "good")
                returnToApp()
                step = "the reopen action"
                _ = try await awaitStatus(client, "the reopen action") { reopenAction(in: $0)?.planIDs.contains(route.planID) == true }
                step = "the reopen that waits"
                let ended = Latest<Bool>()
                let reopening = Task { () -> Result<PlanRoute, Error> in
                    defer { ended.set(true) }
                    do { return .success(try await client.openPlan(plan, authorization: lab.authorization)) } catch { return .failure(error) }
                }
                try await Task.sleep(nanoseconds: 300_000_000)
                try expect(ended.value != true, "the reopen ended before the check cancelled it, so it did not wait for a path")
                let cancelled = Date()
                reopening.cancel()
                let outcome = await reopening.value
                try expect(Date().timeIntervalSince(cancelled) < 3, "the cancelled reopen took \(Date().timeIntervalSince(cancelled)) s to end")
                switch outcome {
                case .success: throw Failure(description: "the cancelled reopen returned a route")
                case .failure(let error): try expect(error is CancellationError, "the cancelled reopen ended with \(error)")
                }
                step = "the reopen after the path came back"
                try await lab.setMode(coord: "good", signal: "good")
                let reopened = try await openWhenRunnable(client, plan, lab.authorization)
                try expect(isLive(native, reopened), "the reopen after the path came back is not live")
                await client.closePlan(reopened)
            } catch {
                await client.close()
                throw Failure(description: "\(step): \(error)")
            }
            await client.close()
        }
        await labCheck("the app leaving suspends the client with no background claim and leaves the one with a claim working") { lab in
            let claimHandle = Latest<UInt>()
            let plainHandle = Latest<UInt>()
            let claimDevice = lab.newDevice("claim")
            let plainDevice = lab.newDevice("plain")
            let claiming = try await lab.enrolledClient(device: claimDevice, storageKey: name(), path: .automatic, handle: claimHandle)
            let plain: SiloDirectClient
            do {
                plain = try await lab.enrolledClient(device: plainDevice, storageKey: name(), path: .automatic, handle: plainHandle)
            } catch {
                await claiming.close()
                throw error
            }
            do {
                let claimNative = try unwrap(claimHandle.value)
                let plainNative = try unwrap(plainHandle.value)
                var routes: [PlanRoute] = []
                for (client, device) in [(claiming, claimDevice), (plain, plainDevice)] {
                    _ = try await awaitStatus(client, "a direct path") { $0.path == .direct }
                    routes.append(try await openWhenRunnable(client, try await lab.directPlan(device: device), lab.authorization))
                }
                let claimRoute = routes[0]
                let plainRoute = routes[1]
                try expect(isLive(claimNative, claimRoute) && isLive(plainNative, plainRoute), "the control: a route is not live before the app leaves")
                // The claim is the claiming client's own: the other client holds none, so it is the one that suspends.
                await claiming.setBackgroundActive(true)
                leaveApp()
                try await waitFor("the client with no claim to close its route") { !isLive(plainNative, plainRoute) }
                try expect(isLive(claimNative, claimRoute), "the client with the claim lost its route when the app left")
                returnToApp()
                let plainStatus = try await awaitStatus(plain, "the reopen action of the client with no claim") { reopenAction(in: $0) != nil }
                try expect(reopenAction(in: plainStatus)?.planIDs == [plainRoute.planID], "the reopen action is \(plainStatus.actions)")
                let claimStatus = try await claiming.status()
                try expect(reopenAction(in: claimStatus) == nil && isLive(claimNative, claimRoute), "the client with the claim was suspended: \(claimStatus.actions)")
            } catch {
                await claiming.close()
                await plain.close()
                throw error
            }
            await claiming.close()
            await plain.close()
        }
        write()
    }

    private func unwrap<T>(_ value: T?) throws -> T {
        guard let value else { throw Failure(description: "unexpected nil") }
        return value
    }

    private func write() {
        guard let folder = FileManager.default.urls(for: .documentDirectory, in: .userDomainMask).first else { return }
        try? lines.joined(separator: "\n").appending("\n").write(to: folder.appendingPathComponent("key-checks.txt"), atomically: true, encoding: .utf8)
    }
}
