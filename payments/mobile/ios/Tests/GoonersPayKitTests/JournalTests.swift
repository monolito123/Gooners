import Foundation
import XCTest
@testable import GoonersPayKit

final class JournalTests: XCTestCase {
    let device = NostrKeys.generate()
    let root = NostrKeys.generate()

    private func content(_ e: NostrEvent) throws -> [String: JSONValue] {
        guard case let .object(o) = try JSONDecoder().decode(JSONValue.self, from: Data(e.content.utf8)) else { throw URLError(.cannotParseResponse) }
        return o
    }

    func testEntriesChainBeforeTheKeyIsUnwrapped() throws {
        let store = MemoryJournalStore()
        let j = Journal(store: store, devicePubkeyHex: device.publicKeyHex, merchantRootPubHex: root.publicKeyHex, appVersion: "0.1.0")
        let a = try j.append("session_start")
        let b = try j.append("tap_started", fields: ["amount": Journal.amount(Money(4590))])
        let c = try j.append("auth_result")
        XCTAssertEqual(try content(a)["prev"], .null)
        XCTAssertEqual(try content(b)["prev"], .string(a.id))
        XCTAssertEqual(try content(c)["prev"], .string(b.id))
        XCTAssertEqual(try content(c)["seq"], .int(3))
        XCTAssertTrue(j.toUpload().isEmpty) // nothing is sent unsigned
        XCTAssertEqual(j.unsignedCount, 3)

        XCTAssertEqual(try j.signPending(device), 3)
        let signed = j.toUpload()
        XCTAssertEqual(signed.map(\.id), [a.id, b.id, c.id]) // signing does not change IDs
        XCTAssertTrue(signed.allSatisfy { $0.verify() })

        // The journal survives a restart, and the platform asks again for entry 2.
        let again = Journal(store: store, devicePubkeyHex: device.publicKeyHex, merchantRootPubHex: root.publicKeyHex, appVersion: "0.1.0")
        try again.record(sent: signed, status: JournalStatus(status: "platform_behind", missing: [[2, 2]]))
        XCTAssertEqual(again.toUpload().map(\.id), [b.id])
        try again.record(sent: [signed[1]], status: JournalStatus(status: "consistent"))
        XCTAssertTrue(again.toUpload().isEmpty)
        XCTAssertEqual(again.head, c.id)
        XCTAssertEqual(try content(again.append("session_end"))["prev"], .string(c.id))
    }

    /// The day's cash: what the platform has not heard of yet is what this phone adds to its total.
    func testCashIsCountedOnce() throws {
        let clock = Moment(1_793_295_000) // 29/10/2026 14:30 in Brasília
        let j = Journal(store: MemoryJournalStore(), devicePubkeyHex: device.publicKeyHex, merchantRootPubHex: root.publicKeyHex, appVersion: "0.1.0", clock: { clock.now })
        let day = "2026-10-29", next = "2026-10-30"
        func missing() -> CashTotal { j.cashNotCounted(from: day, to: day) }
        func upload() throws {
            try j.signPending(device)
            try j.record(sent: j.toUpload(), status: JournalStatus(status: "consistent"))
        }
        XCTAssertEqual(missing(), CashTotal())
        let a = try j.cashSale(Money(1_250))
        clock.now += 60
        let b = try j.cashSale(Money(3_000))
        XCTAssertEqual(missing(), CashTotal(sales: 2, gross: 4_250))
        XCTAssertEqual(j.cashSales(from: day, to: day).map(\.id), [b.id, a.id])
        XCTAssertEqual(j.cashSales(from: day, to: day)[0], Journal.CashSale(id: b.id, amount: Money(3_000), at: Date(timeIntervalSince1970: TimeInterval(clock.now))))
        try upload()
        XCTAssertEqual(missing(), CashTotal()) // the platform counts them now
        try j.undoCashSale(a.id)
        XCTAssertEqual(missing(), CashTotal(sales: -1, gross: -1_250)) // and one too many
        XCTAssertEqual(j.cashSales(from: day, to: day).map(\.id), [b.id])
        let c = try j.cashSale(Money(700))
        try j.undoCashSale(c.id)
        try j.undoCashSale(c.id)
        XCTAssertEqual(missing(), CashTotal(sales: -1, gross: -1_250))
        try upload()
        XCTAssertEqual(missing(), CashTotal())

        // Brasília's days: 23:59 is today's, a minute later is tomorrow's.
        clock.now = 1_793_329_199 // 2026-10-30T02:59:59Z
        try j.cashSale(Money(100))
        clock.now += 1
        try j.cashSale(Money(200))
        XCTAssertEqual(missing(), CashTotal(sales: 1, gross: 100))
        XCTAssertEqual(j.cashNotCounted(from: next, to: next), CashTotal(sales: 1, gross: 200))
        XCTAssertEqual(j.cashNotCounted(from: day, to: next), CashTotal(sales: 2, gross: 300))
        XCTAssertEqual(j.cashSales(from: day, to: next).count, 3)
        XCTAssertEqual(j.cashNotCounted().sales, 2) // of any day
    }

    /// The cashier is told that a sale could not be noted down, so it is nowhere: not in the day's total, nor in the chain.
    func testWhatCannotBeWrittenDownDidNotHappen() throws {
        let disk = Disk()
        let j = Journal(store: disk, devicePubkeyHex: device.publicKeyHex, merchantRootPubHex: root.publicKeyHex, appVersion: "0.1.0")
        let a = try j.cashSale(Money(500))
        disk.full = true
        XCTAssertThrowsError(try j.cashSale(Money(700)))
        XCTAssertThrowsError(try j.undoCashSale(a.id))
        XCTAssertEqual(j.head, a.id)
        XCTAssertEqual(j.cashNotCounted(), CashTotal(sales: 1, gross: 500))
        disk.full = false
        try j.undoCashSale(a.id)
        XCTAssertEqual(j.lastSeq, 2)
        XCTAssertEqual(j.cashNotCounted(), CashTotal())
    }

    private final class Moment: @unchecked Sendable {
        var now: Int64
        init(_ now: Int64) { self.now = now }
    }

    private final class Disk: JournalStore, @unchecked Sendable {
        var full = false
        func read() -> Data? { nil }
        func write(_ data: Data) throws { if full { throw CocoaError(.fileWriteOutOfSpace) } }
    }

    func testOnlyTheDeviceKeySigns() throws {
        let j = Journal(store: MemoryJournalStore(), devicePubkeyHex: device.publicKeyHex, merchantRootPubHex: root.publicKeyHex, appVersion: "0.1.0")
        try j.append("session_start")
        XCTAssertThrowsError(try j.signPending(root))
    }

    func testACorruptStoreStartsAFreshJournal() throws {
        let j = Journal(store: MemoryJournalStore(Data("{not json".utf8)), devicePubkeyHex: device.publicKeyHex, merchantRootPubHex: root.publicKeyHex, appVersion: "0.1.0")
        XCTAssertNil(j.head)
        XCTAssertEqual(try content(j.append("session_start"))["seq"], .int(1))
    }
}
