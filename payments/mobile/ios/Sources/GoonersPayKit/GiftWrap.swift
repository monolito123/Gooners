import Foundation

/// An event only one key can read (NIP-59): its author seals it, and a key used once wraps the seal,
/// so that whoever passes it on learns neither who wrote it nor what it says.
public enum GiftWrap {
    /// A wrap that relays pass on and never keep.
    public static let ephemeral = 21059
    private static let seal = 13

    /// `inner`, which `author` signed, for the holder of `to`.
    public static func wrap(_ inner: NostrEvent, author: NostrKeys, to: String) throws -> NostrEvent {
        let sealed = try NostrEvent(createdAt: inner.createdAt, kind: seal, tags: [],
                                    content: Nip44.encrypt(inner.json(), key: Nip44.conversationKey(author, to))).signed(by: author)
        let once = NostrKeys.generate()
        defer { once.wipe() }
        return try NostrEvent(createdAt: inner.createdAt, kind: ephemeral, tags: [["p", to]],
                              content: Nip44.encrypt(sealed.json(), key: Nip44.conversationKey(once, to))).signed(by: once)
    }

    /// What a wrap for `mine` holds; nil when a layer is not what it says it is.
    public static func open(_ wrap: NostrEvent, _ mine: NostrKeys) -> NostrEvent? {
        guard wrap.kind == ephemeral, wrap.verify(), let sealed = event(in: wrap, mine), sealed.kind == seal, sealed.tags.isEmpty, sealed.verify(),
              let inner = event(in: sealed, mine), inner.pubkey == sealed.pubkey, inner.verify() else { return nil }
        return inner
    }

    private static func event(in e: NostrEvent, _ mine: NostrKeys) -> NostrEvent? {
        guard let key = try? Nip44.conversationKey(mine, e.pubkey), let text = try? Nip44.decrypt(e.content, key: key) else { return nil }
        return try? JSONDecoder().decode(NostrEvent.self, from: Data(text.utf8))
    }
}
