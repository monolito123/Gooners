import Foundation

/// One of the shop's phones on the screen "Aparelhos" (docs/02 §8.10).
public struct ShopPhone: Sendable, Equatable, Identifiable {
    public var id: String { pubkeyHex }
    /// The platform's ID; nil while it has not answered and only the owner's own list is known.
    public var deviceID: String?
    public var pubkeyHex: String
    public var platform: String
    public var name: String
    /// What is known of it, in words.
    public var line: String
    public var own: Bool
    /// Stopped, and still on the owner's list: the owner takes it off, or gives it back.
    public var stopped: Bool
    /// Another phone of the shop stopped it, so payouts wait for that answer.
    public var holdsPayouts: Bool

    /// What the platform says of the shop's phones: those that wait for the owner's answer, this one, then the others.
    public static func of(_ devices: [Device], own: String, zone: TimeZone = .current) throws -> [ShopPhone] {
        let all = try devices.filter { $0.status == "active" || $0.listed == true }.map { d in
            let pub = try Bech32.decode(hrp: "npub", d.deviceNpub).hex
            let stopped = d.status != "active"
            return ShopPhone(deviceID: d.id, pubkeyHex: pub, platform: d.platform ?? "", name: Wording.phone(d), line: Wording.phoneLine(d, devices, zone: zone),
                             own: pub == own, stopped: stopped, holdsPayouts: stopped && d.revokedBy == "device" && d.revokedByDevice != d.id)
        }
        return all.filter(\.stopped) + all.filter { $0.own && !$0.stopped } + all.filter { !$0.own && !$0.stopped }
    }

    /// The owner's own list, while the platform does not answer.
    public static func of(_ list: [DeviceList.Entry], own: String) -> [ShopPhone] {
        list.map { e in
            let blank = e.label.trimmingCharacters(in: .whitespaces).isEmpty
            return ShopPhone(deviceID: nil, pubkeyHex: e.pubkeyHex, platform: e.platform, name: blank ? Wording.system(e.platform) : e.label,
                             line: Wording.system(e.platform), own: e.pubkeyHex == own, stopped: false, holdsPayouts: false)
        }
    }
}

extension Enrollment {
    /// The owner's phone was stopped and is back in the owner's hands: with a new code, the root key
    /// it still holds signs a list that names it again. Refuses a code that is not for that.
    public func leadsBack(merchantID: String, root: String) throws {
        guard merchantId == merchantID else { throw OwnerPhoneError.otherShopsCode }
        guard let rootNpub, try Bech32.decode(hrp: "npub", rootNpub).hex == root else { throw OwnerPhoneError.rootReplaced }
    }
}
