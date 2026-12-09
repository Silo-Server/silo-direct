import ShunpikeDevice
import XCTest

@testable import SiloDirect

// These tests use the Keychain. On iOS and tvOS the simulator allows it to any test bundle; on macOS the data protection
// keychain needs a signed, provisioned process, so the macOS job builds the package and does not run these.

final class NodeKeyStoreTests: XCTestCase {
    private func randomName() -> String { "test-" + UUID().uuidString }

    func testLoadFindsNothingBeforeSave() throws {
        let store = try XCTUnwrap(NodeKeyStore(storageKey: randomName()))
        XCTAssertNil(try store.load())
    }

    func testSaveThenLoadReturnsTheKeyAndSaveReplaces() throws {
        let name = randomName()
        let store = try XCTUnwrap(NodeKeyStore(storageKey: name))
        let first = Data(repeating: 1, count: 32)
        let second = Data(repeating: 2, count: 32)
        try store.save(first)
        XCTAssertEqual(try store.load(), first)
        try store.save(second)
        XCTAssertEqual(try store.load(), second)
        // A second store with the same name finds the same key.
        XCTAssertEqual(try XCTUnwrap(NodeKeyStore(storageKey: name)).load(), second)
    }

    func testOtherNamesNeverShareAKey() throws {
        let a = try XCTUnwrap(NodeKeyStore(storageKey: randomName()))
        let b = try XCTUnwrap(NodeKeyStore(storageKey: randomName()))
        try a.save(Data(repeating: 3, count: 32))
        XCTAssertNil(try b.load())
    }

    func testStorageKeyBounds() {
        XCTAssertNil(NodeKeyStore(storageKey: ""))
        XCTAssertNil(NodeKeyStore(storageKey: String(repeating: "a", count: 1025)))
        XCTAssertNotNil(NodeKeyStore(storageKey: String(repeating: "a", count: 1024)))
        // The bound counts UTF-8 bytes, not characters: 513 two-byte characters are 1026 bytes.
        XCTAssertNil(NodeKeyStore(storageKey: String(repeating: "é", count: 513)))
    }
}

final class ClientTests: XCTestCase {
    private let base = URL(string: "https://media.example.test")!

    func testCreateReadStatusAndClose() async throws {
        let client = try SiloDirectClient(baseURL: base, deviceID: "test-device", storageKey: "test-" + UUID().uuidString)
        let status = try await client.status()
        // With no capability the client advises regular and has no action for the app.
        XCTAssertEqual(status.advice, "regular")
        XCTAssertTrue(status.actions.isEmpty)
        await client.close()
        await client.close()
    }

    func testTheNodeKeyIsStoredAndTheNextClientKeepsIt() async throws {
        let name = "test-" + UUID().uuidString
        let first = try SiloDirectClient(baseURL: base, deviceID: "test-device", storageKey: name)
        let stored = try XCTUnwrap(NodeKeyStore(storageKey: name)).load()
        XCTAssertEqual(stored?.count, 32)
        await first.close()
        let second = try SiloDirectClient(baseURL: base, deviceID: "test-device", storageKey: name)
        XCTAssertEqual(try XCTUnwrap(NodeKeyStore(storageKey: name)).load(), stored)
        await second.close()
    }

    func testAnInvalidStorageKeyIsInvalidArgument() {
        XCTAssertThrowsError(try SiloDirectClient(baseURL: base, deviceID: "test-device", storageKey: "")) { error in
            XCTAssertEqual((error as? SiloDirectError)?.code, .invalidArgument)
        }
    }

    func testABadBaseURLIsInvalidArgument() {
        let ftp = URL(string: "ftp://media.example.test")!
        XCTAssertThrowsError(try SiloDirectClient(baseURL: ftp, deviceID: "test-device", storageKey: "test-" + UUID().uuidString)) { error in
            XCTAssertEqual((error as? SiloDirectError)?.code, .invalidArgument)
        }
    }

    func testAnUnknownEnrollIDIsStale() async throws {
        let client = try SiloDirectClient(baseURL: base, deviceID: "test-device", storageKey: "test-" + UUID().uuidString)
        do {
            try await client.setTicket(enrollID: "no-such-enroll", ticket: "ticket", expiresAtUnixMs: 4_102_444_800_000)
            XCTFail("setTicket accepted an enroll ID that no action carries")
        } catch let error as SiloDirectError {
            XCTAssertEqual(error.code, .stale)
        }
        await client.close()
    }
}
