import Foundation

/// What a shop signs for everybody to read (docs/03 §4.5). The platform makes the same events from
/// what it knows and takes no other, so both sides build them by one rule (conformance vectors,
/// public_events).
public enum PublicEvents {
    /// A link, for the key of the phone that made it: one that anybody pays is for everybody to find
    /// (kind 37710), and what one customer owes goes only where its address goes (7710). `root` is
    /// the shop's root key. Nil when the link's end is no date.
    public static func link(_ l: PaymentLink, root: String, at: Int64) -> NostrEvent? {
        let end = l.expiresAt.map { ISO8601DateFormatter().date(from: $0) }
        if case .some(.none) = end { return nil }
        var content: [String: JSONValue] = [
            "v": .int(1),
            "amount": .object(["value": .int(l.amount), "currency": .string(l.currency), "exponent": .int(2)]),
            "methods": .array([.string("pix")]),
            "checkout_url": .string(l.url),
        ]
        var tags: [[String]] = []
        if l.singleUse {
            content["request_id"] = .string(l.id)
            content["description"] = .string(l.title)
            content["expires_at"] = l.expiresAt.map { .string($0) } ?? .null
        } else {
            content["title"] = .string(l.title)
            tags = [["d", String(l.url[(l.url.lastIndex(of: "/").map(l.url.index(after:)) ?? l.url.startIndex)...])], ["title", l.title], ["price", Money(l.amount).decimal(), l.currency]]
        }
        tags.append(["merchant", root])
        if case let .some(.some(date)) = end { tags.append(["expiration", String(Int64(date.timeIntervalSince1970))]) }
        return NostrEvent(createdAt: at, kind: l.singleUse ? 7710 : 37710, tags: tags, content: JSONValue.object(content).canonical)
    }

    /// The shop's profile, for its root key (kind 17711).
    public static func profile(_ p: ProfileContent, at: Int64) throws -> NostrEvent {
        let content = try JSONDecoder().decode(JSONValue.self, from: GoonersPayAPI.encoder.encode(p)).canonical
        return NostrEvent(createdAt: at, kind: 17711, tags: [["v", "1"]] + p.receipts.relays.map { ["relay", $0] }, content: content)
    }
}
