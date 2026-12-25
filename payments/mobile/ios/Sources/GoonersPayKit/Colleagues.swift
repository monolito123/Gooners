import Foundation
import Observation

/// Another phone of the shop that can take a card now.
public struct CardPhone: Sendable, Equatable, Hashable, Identifiable {
    /// Its device key, which stays the same.
    public var device: String
    public var name: String
    public var id: String { device }

    public init(device: String, name: String) {
        self.device = device
        self.name = name
    }
}

/// A card sale that one phone of the shop asks another to take.
public struct Asked: Sendable, Equatable {
    public var payment: String
    public var amount: Money
    /// Credit or debit.
    public var method: PayMethod
    public var installments = 1
    /// What it is for, when the phone that asks says so.
    public var display: String?
    /// The name of the phone that asks.
    public var from = ""
}

/// What the phone that was asked says of the sale.
public struct Answer: Sendable, Equatable {
    /// Nil while it has said nothing.
    public var state: ChargeMessage.State?
    /// The payment that goes on with the card's PIN (ChargeMessage.goesOnAs).
    public var goesOnAs: String?
    /// Nothing was heard from it for a while. It is asked all the same.
    public var silent = false
    /// Because this phone itself does not reach the others now.
    public var apart = false

    public init(state: ChargeMessage.State? = nil, goesOnAs: String? = nil, silent: Bool = false, apart: Bool = false) {
        self.state = state
        self.goesOnAs = goesOnAs
        self.silent = silent
        self.apart = apart
    }

    /// The card was read there: the sale cannot be called off any more.
    public var sent: Bool { state == .authorizing || state == .approved || state == .declined }
}

/// The shop's phones among themselves (docs/03 §4.6): a card sale made on one of them is paid on another,
/// which has the reader, or the customer. They only say to each other what to do and how it goes. The
/// payment is made, charged and ended at the platform, and what it says of the payment is what counts.
///
/// The phone that asks asks again every few seconds, and the other says each time how the sale stands: so
/// nothing depends on one message arriving, and a phone nobody asks any more takes the sale off its screen.
@MainActor @Observable
public final class Colleagues {
    /// The shop's phones as the platform last said.
    public private(set) var phones: [Device] = []
    /// The relays the session names. A platform without any has no phones that reach each other.
    public var relays: [String] = []
    /// What another phone asks for: on the screen until somebody here answers, or that phone gives up.
    public private(set) var request: Asked?

    @ObservationIgnored private let me: MessageIdentity
    @ObservationIgnored private let line: Line
    /// The shop's root key; empty while this phone does not know it.
    @ObservationIgnored private let root: () -> String
    /// The shop's phones, from the platform; nil when it cannot be asked without somebody's face.
    @ObservationIgnored private let phonesNow: () async throws -> [Device]?
    /// This phone is in the middle of a sale.
    @ObservationIgnored private let busy: () -> Bool
    /// This phone takes cards now.
    @ObservationIgnored private let takesCards: () -> Bool
    @ObservationIgnored private let clock: @Sendable () -> Int64
    @ObservationIgnored private let again: Duration
    /// After so many seconds without an answer, the one who waits is told.
    @ObservationIgnored private let silentAfter: Int64
    @ObservationIgnored private var askedAt: Int64 = 0
    @ObservationIgnored private var jobs: [String: Job] = [:]
    @ObservationIgnored private var waiting: [String: Waiting] = [:]
    @ObservationIgnored private var listener: Task<Void, Never>?

    /// A sale this phone was asked to take. It is remembered for a while: its messages may come late.
    fileprivate final class Job {
        let asked: Asked
        let device: String
        var key: String
        let ttl: Int64
        var heardAt: Int64
        var state: ChargeMessage.State
        var goesOnAs: String?
        var calledOff = false
        var onCallOff: (() -> Void)?

        init(_ asked: Asked, _ h: ChargeMessage.Heard, at: Int64, _ state: ChargeMessage.State) {
            (self.asked, device, key, ttl, heardAt, self.state) = (asked, h.device, h.key, h.message.ttl, at, state)
        }
    }

    /// A sale this phone handed over, for as long as the checkout follows it.
    private final class Waiting {
        let device: String
        var heardAt: Int64
        var answer = Answer()
        var told: Answer?
        let said: (Answer) -> Void

        init(_ device: String, at: Int64, _ said: @escaping (Answer) -> Void) { (self.device, heardAt, self.said) = (device, at, said) }
    }

    public init(me: MessageIdentity, line: Line, root: @escaping () -> String, phonesNow: @escaping () async throws -> [Device]?, busy: @escaping () -> Bool,
                takesCards: @escaping () -> Bool = { true }, clock: @escaping @Sendable () -> Int64 = { Int64(Date().timeIntervalSince1970) },
                again: Duration = .seconds(3), silentAfter: Int64 = 10) {
        self.me = me
        self.line = line
        self.root = root
        self.phonesNow = phonesNow
        self.busy = busy
        self.takesCards = takesCards
        self.clock = clock
        self.again = again
        self.silentAfter = silentAfter
        let heard = line.heard
        line.changed = { [weak self] in self?.waiting.values.forEach { self?.tell($0) } }
        listener = Task { [weak self] in
            for await wrap in heard { await self?.hear(wrap) }
        }
    }

    deinit { listener?.cancel() }

    // MARK: the shop's phones

    public func know(_ devices: [Device]) { phones = devices }

    /// This phone leaves the shop.
    public func forget() {
        phones = []
        relays = []
        request = nil
        jobs = [:]
        askedAt = 0
    }

    /// Asks the platform which phones the shop has, unless it has just been asked; false without an answer.
    @discardableResult func refresh() async -> Bool {
        guard clock() - askedAt >= 10 else { return false }
        askedAt = clock()
        do {
            guard let now = try await phonesNow() else {
                askedAt = 0 // nobody was asked: the next one may be
                return false
            }
            know(now)
            return true
        } catch {
            return false
        }
    }

    /// The relays to stay on while the app is on screen: the session's, for as long as the shop has another phone.
    public var wanted: [String] { phones.filter { $0.status == "active" }.count > 1 ? relays : [] }

    /// Keeps the line up over the `wanted` relays until cancelled: started anew each time they change.
    public func stay(on relays: [String]) async { await line.stay(relays) }

    /// The others that can take a card now, the one used last first: each has a terminal, and its app has been open today.
    public var cardPhones: [CardPhone] {
        guard !relays.isEmpty else { return [] }
        let now = clock()
        return phones.filter { d in
            guard d.status == "active", d.terminalId != nil, let device = d.pubkey, device != me.vouched?.device else { return false }
            return d.messageKey?.vouched(by: device, now: now) == true
        }
        .sorted { ($0.lastSeenAt ?? "") > ($1.lastSeenAt ?? "") }
        .map { CardPhone(device: $0.pubkey ?? "", name: Wording.phone($0)) }
    }

    private func phone(_ device: String) -> Device? { phones.first { $0.status == "active" && $0.pubkey == device } }

    // MARK: what comes

    private func hear(_ wrap: NostrEvent) async {
        guard let inner = GiftWrap.open(wrap, me.keys), let heard = ChargeMessage.read(inner, root: root(), now: clock()) else { return }
        // The device key it names is one of the shop's: the platform is asked about one this phone has not heard of.
        if phone(heard.device) == nil { await refresh() }
        guard let from = phone(heard.device) else { return }
        switch heard.message.action {
        case .charge: asked(heard, from)
        case .cancel: calledOff(heard, from)
        case .status: answered(heard)
        }
    }

    private func say(_ to: String, _ m: ChargeMessage) {
        let shop = root()
        guard let vouched = me.vouched, !shop.isEmpty, let e = try? m.event(to: to, root: shop, from: me.keys, vouched: vouched, at: clock()),
              let wrap = try? GiftWrap.wrap(e, author: me.keys, to: to) else { return }
        line.send(wrap)
    }

    // MARK: the phone that is asked

    private func job(_ h: ChargeMessage.Heard, _ from: Device, _ state: ChargeMessage.State) -> Job? {
        let m = h.message
        guard m.amount.currency == "BRL", m.amount.exponent == 2, (1...Money.maxKeypad).contains(m.amount.value) else { return nil }
        let display = m.display.map { String($0.prefix(40)) }.flatMap { $0.allSatisfy(\.isWhitespace) ? nil : $0 }
        let asked = Asked(payment: m.payment, amount: Money(m.amount.value), method: m.method == .debit ? .debit : .credit,
                          installments: Int(min(max(m.installments ?? 1, 1), 21)), display: display, from: Wording.phone(from))
        let j = Job(asked, h, at: clock(), state)
        jobs[m.payment] = j
        return j
    }

    private func asked(_ h: ChargeMessage.Heard, _ from: Device) {
        let now = clock()
        jobs = jobs.filter { now - $1.heardAt <= Self.remembered || $1.state == .charging || $1.state == .authorizing }
        if let known = jobs[h.message.payment] {
            guard known.device == h.device else { return } // only the phone that asked goes on asking
            (known.key, known.heardAt) = (h.key, now)
            return answer(known)
        }
        guard h.message.method != nil else { return }
        let state: ChargeMessage.State = !takesCards() ? .unable : busy() || request != nil ? .busy : .shown
        guard let new = job(h, from, state) else { return }
        if state == .shown {
            request = new.asked
            watch(new)
        }
        answer(new)
    }

    /// Takes a sale nobody asks for any more off the screen. Asked for again, it comes back.
    private func watch(_ j: Job) {
        Task { [weak self, again] in
            while true {
                try? await Task.sleep(for: again / 3)
                guard let self, self.request?.payment == j.asked.payment else { return }
                if self.clock() - j.heardAt > j.ttl {
                    self.request = nil
                    self.jobs[j.asked.payment] = nil
                    return
                }
            }
        }
    }

    private func calledOff(_ h: ChargeMessage.Heard, _ from: Device) {
        guard let j = jobs[h.message.payment] ?? job(h, from, .ended), j.device == h.device else { return } // what it takes back may come after it
        if j.state == .shown || j.state == .charging {
            j.state = .ended
            if request?.payment == j.asked.payment { request = nil }
            j.calledOff = true
            j.onCallOff?()
        }
        answer(j)
    }

    private func answer(_ j: Job) {
        say(j.key, ChargeMessage(.status, j.asked.payment, .init(j.asked.amount.centavos), state: j.state, goesOnAs: j.goesOnAs))
    }

    /// A sale of another phone that this one takes: the checkout says how it goes.
    @MainActor public final class Taking {
        private let job: Job
        private let team: Colleagues

        fileprivate init(_ job: Job, _ team: Colleagues) { (self.job, self.team) = (job, team) }

        public var asked: Asked { job.asked }
        /// True once the phone that asked took it back, before the card was read.
        public var calledOff: Bool { job.calledOff }
        /// Told when that happens.
        var onCallOff: (() -> Void)? {
            get { job.onCallOff }
            set { job.onCallOff = newValue }
        }

        public func says(_ state: ChargeMessage.State, goesOnAs: String? = nil) {
            job.state = state
            job.heardAt = team.clock()
            if let goesOnAs { job.goesOnAs = goesOnAs }
            team.answer(job)
        }
    }

    private func taking() -> Taking? {
        guard let a = request, let j = jobs[a.payment] else { return nil }
        request = nil
        return Taking(j, self)
    }

    /// "Cobrar": somebody here takes the sale on the screen. Nil when it has just gone.
    public func accept() -> Taking? {
        let taken = taking()
        taken?.says(.charging)
        return taken
    }

    /// "Agora não".
    public func refuse() { taking()?.says(.refused) }

    // MARK: the phone that asks

    /// Asks `phone` to take `sale`, again and again for as long as somebody listens, and passes on each
    /// change in what it answers. It ends only when cancelled: how the sale ends is what the platform says.
    public func hand(_ phone: CardPhone, _ sale: Asked, _ said: @escaping (Answer) -> Void) async {
        let w = Waiting(phone.device, at: clock(), said)
        waiting[sale.payment] = w
        defer { if waiting[sale.payment] === w { waiting[sale.payment] = nil } }
        tell(w)
        line.wake()
        // Its app may have been closed and opened since the list was loaded: it has another message key then.
        let list = Task { if await refresh(), !Task.isCancelled { ask(phone, sale) } }
        defer { list.cancel() }
        while !Task.isCancelled {
            ask(phone, sale)
            try? await Task.sleep(for: again)
            if Task.isCancelled || clock() - w.heardAt < silentAfter { continue }
            w.answer.silent = true
            tell(w)
            line.wake()
            await refresh()
        }
    }

    private func tell(_ w: Waiting) {
        w.answer.apart = w.answer.silent && !line.up
        guard w.told != w.answer else { return }
        w.told = w.answer
        w.said(w.answer)
    }

    /// Takes back what `phone` was asked. When this is lost, it hears nothing more, and the platform refuses its card.
    public func callOff(_ phone: CardPhone, _ sale: Asked) {
        if let key = key(of: phone) { say(key, ChargeMessage(.cancel, sale.payment, .init(sale.amount.centavos))) }
    }

    private func key(of p: CardPhone) -> String? { phone(p.device)?.messageKey?.pubkey }

    private func ask(_ p: CardPhone, _ s: Asked) {
        guard let key = key(of: p) else { return }
        say(key, ChargeMessage(.charge, s.payment, .init(s.amount.centavos), method: s.method == .debit ? .debit : .credit,
                               installments: s.installments > 1 ? Int64(s.installments) : nil, display: s.display))
    }

    private func answered(_ h: ChargeMessage.Heard) {
        guard let state = h.message.state, let w = waiting[h.message.payment], w.device == h.device else { return }
        w.heardAt = clock()
        w.answer = Answer(state: state, goesOnAs: h.message.goesOnAs)
        tell(w)
    }

    /// For how many seconds a sale that ended here is remembered: longer than a message about it can take.
    private static let remembered: Int64 = 600
}
