import Foundation
import ShunpikeDevice
@_spi(Testing) import SiloDirect
import SiloDirectC
import SwiftUI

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

private func expectCode(_ code: SiloDirectError.Code, _ body: () async throws -> Void) async throws {
    do {
        try await body()
    } catch let error as SiloDirectError {
        try expect(error.code == code, "got the error code \(error.code.rawValue), want \(code.rawValue)")
        return
    }
    throw Failure(description: "no error, want the code \(code.rawValue)")
}

private final class Counter: @unchecked Sendable {
    private let lock = NSLock()
    private var value = 0
    func increment() { lock.lock(); value += 1; lock.unlock() }
    var count: Int { lock.lock(); defer { lock.unlock() }; return value }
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
            let client = try SiloDirectClient(baseURL: base, deviceID: "test-device", storageKey: name())
            let status = try await client.status()
            try expect(status.advice == "regular", "advice is \(status.advice)")
            try expect(status.actions.isEmpty, "the client lists \(status.actions.count) actions")
            await client.close()
            await client.close()
        }
        await check("the client stores its node key and the next client keeps it") {
            let name = name()
            let first = try SiloDirectClient(baseURL: base, deviceID: "test-device", storageKey: name)
            let stored = try unwrap(NodeKeyStore(storageKey: name)).load()
            try expect(stored?.count == 32, "no 32-byte key stored after the client started")
            await first.close()
            let second = try SiloDirectClient(baseURL: base, deviceID: "test-device", storageKey: name)
            try expect(try unwrap(NodeKeyStore(storageKey: name)).load() == stored, "the next client changed the stored key")
            await second.close()
        }
        await check("an invalid storage key is invalid_argument") {
            try await expectCode(.invalidArgument) { _ = try SiloDirectClient(baseURL: base, deviceID: "test-device", storageKey: "") }
        }
        await check("a base URL that is not https is invalid_argument") {
            let ftp = URL(string: "ftp://media.example.test")!
            try await expectCode(.invalidArgument) { _ = try SiloDirectClient(baseURL: ftp, deviceID: "test-device", storageKey: name()) }
        }
        await check("an enroll ID that no action carries is stale") {
            let client = try SiloDirectClient(baseURL: base, deviceID: "test-device", storageKey: name())
            do {
                try await expectCode(.stale) { try await client.setTicket(enrollID: "no-such-enroll", ticket: "ticket", expiresAtUnixMs: 4_102_444_800_000) }
            } catch {
                await client.close()
                throw error
            }
            await client.close()
        }
        await check("a client whose first key save fails is closed, not left running") {
            let healthy = try SiloDirectClient(baseURL: base, deviceID: "test-device", storageKey: name())
            try expect(isOpen(SiloDirectClient.newestHandle), "the control: a started client's handle is not open")
            await healthy.close()
            SiloDirectClient.failKeySaves = true
            defer { SiloDirectClient.failKeySaves = false }
            try await expectCode(.internal) { _ = try SiloDirectClient(baseURL: base, deviceID: "test-device", storageKey: name()) }
            let failed = SiloDirectClient.newestHandle
            try expect(failed != 0, "no client was created before the save failed")
            try expect(!isOpen(failed), "the client whose constructor threw is still open")
        }
        await check("a closed client reports closed") {
            let client = try SiloDirectClient(baseURL: base, deviceID: "test-device", storageKey: name())
            await client.close()
            try await expectCode(.closed) { _ = try await client.speedComparison() }
            try await expectCode(.closed) { _ = try await client.status() }
        }
        await check("the status stream yields a change, not each timed-out wait") {
            SiloDirectClient.setWaitTimeoutMs(200)
            defer { SiloDirectClient.setWaitTimeoutMs(30_000) }
            let client = try SiloDirectClient(baseURL: base, deviceID: "test-device", storageKey: name())
            let seen = Counter()
            let collector = Task { for await _ in client.statuses { seen.increment() } }
            // About seven waits time out in this time; none changes the status.
            try await Task.sleep(nanoseconds: 1_500_000_000)
            await client.close()
            await collector.value
            try expect(seen.count == 1, "the stream yielded \(seen.count) statuses, want the first one only")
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
