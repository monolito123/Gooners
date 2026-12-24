import Foundation
import Observation

/// The shop's payment links, and what it shows of itself to everybody (docs/05 §2.10). The phone that
/// makes a link signs it, once the platform's answer says what was typed. Whether that arrives changes
/// nothing for the customer: a link works without it.
@MainActor @Observable
public final class ShopLinks {
    /// How long the platform takes a signature after it was made.
    nonisolated public static let signedFor: Int64 = 600

    /// The shop's links, the newest first; nil until the platform has said which there are.
    public private(set) var links: [PaymentLink]?
    /// Where the older ones begin, when there are any.
    public private(set) var next: String?
    /// The link on the screen.
    public private(set) var shown: PaymentLink?
    /// What the shop shows of itself, once it is known.
    public private(set) var profile: PublicProfile?

    @ObservationIgnored private let every: Duration
    @ObservationIgnored private let now: @Sendable () -> Int64
    @ObservationIgnored private var watching: Task<Void, Never>?
    @ObservationIgnored private var handing: Task<Void, Never>?

    public init(every: Duration = .seconds(4), now: @escaping @Sendable () -> Int64 = { Int64(Date().timeIntervalSince1970) }) {
        self.every = every
        self.now = now
    }

    public func refresh(_ a: GoonersPayAPI.Authed) async throws {
        let page = try await a.paymentLinks()
        (links, next) = (page.data, page.nextCursor)
    }

    /// The links before those on the screen.
    public func more(_ a: GoonersPayAPI.Authed) async throws {
        guard let from = next else { return }
        let page = try await a.paymentLinks(after: from)
        guard next == from else { return } // two taps, one page
        (links, next) = ((links ?? []) + page.data, page.nextCursor)
    }

    /// Makes a link and puts it on the screen. `key` is the phone's own, taken first: who does not
    /// unlock it makes no link. It signs only what the platform's answer has as it was typed.
    public func create(_ a: GoonersPayAPI.Authed, _ typed: LinkCreate, root: String, key: () async throws -> NostrKeys) async throws {
        let k = try await key()
        defer { k.wipe() }
        let made = try await a.createLink(typed)
        let signed = Self.says(made, typed) ? try PublicEvents.link(made, root: root, at: now())?.signed(by: k) : nil
        links = [made] + (links ?? []).filter { $0.id != made.id }
        show(a, made)
        if let signed { hand(a, made.id, signed) }
    }

    /// Whether the platform made what was asked of it: the phone signs nothing else.
    nonisolated static func says(_ l: PaymentLink, _ typed: LinkCreate) -> Bool {
        let date = { (iso: String) in ISO8601DateFormatter().date(from: iso) }
        return l.title == typed.title && l.amount == typed.amount && l.currency == "BRL" && l.singleUse == typed.singleUse
            && (typed.expiresAt == nil || l.expiresAt.flatMap(date) == typed.expiresAt.flatMap(date))
    }

    /// Hands in a signature until the platform has answered. It takes none that is older than ten minutes.
    private func hand(_ a: GoonersPayAPI.Authed, _ id: String, _ signed: NostrEvent) {
        handing?.cancel()
        handing = Task { [every, now] in
            var wait = every
            while await a.live, now() - signed.createdAt < Self.signedFor { // never asks for a face
                do {
                    _ = try await a.signLink(id, signed)
                    return
                } catch let e as APIError where e.refusal {
                    return // it was paid or closed meanwhile
                } catch {}
                guard (try? await Task.sleep(for: wait)) != nil else { return }
                wait *= 2
            }
        }
    }

    /// Puts a link on the screen, and follows it there while it can be paid.
    public func show(_ a: GoonersPayAPI.Authed, _ l: PaymentLink) {
        shown = l
        watching?.cancel()
        watching = Task { [weak self, every] in
            var wait = every
            while let s = self?.shown, s.id == l.id, s.open {
                guard (try? await Task.sleep(for: wait)) != nil else { return }
                if await a.live, let again = try? await a.paymentLink(l.id), !Task.isCancelled { self?.seen(again) }
                wait = min(wait * 5 / 4, every * 8)
            }
        }
    }

    public func hide() {
        watching?.cancel()
        shown = nil
    }

    /// Ends the link on the screen. Refused because the customer had just paid, the link says so.
    public func close(_ a: GoonersPayAPI.Authed) async throws {
        guard let l = shown else { return }
        do {
            seen(try await a.closeLink(l.id))
        } catch let e as APIError {
            if e.status == 409, let again = try? await a.paymentLink(l.id) { seen(again) }
            throw e
        }
    }

    private func seen(_ l: PaymentLink) {
        links = links?.map { $0.id == l.id ? l : $0 }
        if shown?.id == l.id { shown = l }
    }

    // MARK: what the shop shows of itself, on the owner's phone

    public func loadProfile(_ a: GoonersPayAPI.Authed) async throws { profile = try await a.publicProfile() }

    /// The addresses of new links begin with `name` from now on; those there are go on working.
    public func rename(_ a: GoonersPayAPI.Authed, _ name: String) async throws {
        profile = try await a.choosePublicName(name.trimmingCharacters(in: .whitespacesAndNewlines))
    }

    /// Publishes `p`, which the owner has read, signed with the root key. `platformKeys` are the keys
    /// this app takes receipts from: the owner cannot tell one from another, so the app does.
    public func publish(_ a: GoonersPayAPI.Authed, _ p: ProfileContent, platformKeys: Set<String> = [], root: () async throws -> NostrKeys) async throws {
        guard p.v == 1, platformKeys.isEmpty || platformKeys.contains(p.receipts.signer) else { throw NotTyped(message: Wording.profileUnknown) }
        let k = try await root()
        defer { k.wipe() }
        profile = try await a.publishProfile(PublicEvents.profile(p, at: now()).signed(by: k))
    }

    public func withdraw(_ a: GoonersPayAPI.Authed) async throws {
        try await a.withdrawProfile()
        try await loadProfile(a)
    }

    /// The phone's keys are gone, and with them whose links these were.
    public func forget() {
        watching?.cancel()
        handing?.cancel()
        (links, next, shown, profile) = (nil, nil, nil, nil)
    }
}
