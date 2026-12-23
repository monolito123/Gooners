import Foundation
import GoonersPayKit

/// A file in Application Support: written atomically, encrypted by the device until first
/// unlock, and excluded from backups. The terminal journal is one.
final class FileJournalStore: JournalStore, @unchecked Sendable {
    private let url: URL
    private let lock = NSLock()

    init(_ name: String = "journal.json") {
        let dir = FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask)[0]
        try? FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        url = dir.appendingPathComponent(name)
    }

    func read() -> Data? { lock.withLock { try? Data(contentsOf: url) } }

    func write(_ data: Data) throws {
        try lock.withLock {
            try data.write(to: url, options: [.atomic, .completeFileProtectionUntilFirstUserAuthentication])
            var u = url
            var values = URLResourceValues()
            values.isExcludedFromBackup = true
            try? u.setResourceValues(values)
        }
    }

    func delete() { lock.withLock { _ = try? FileManager.default.removeItem(at: url) } }
}

/// The sales without an end yet, in a file before a card is sent (docs/05 §3.3).
@MainActor
final class StoredSales: SaleMemory {
    private let file = FileJournalStore("open-sales.json")

    var text: String {
        get { file.read().map { String(decoding: $0, as: UTF8.self) } ?? "" }
        set { try? file.write(Data(newValue.utf8)) }
    }
}
