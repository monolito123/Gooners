import Foundation
#if canImport(FoundationNetworking)
import FoundationNetworking
#endif
#if canImport(Security)
import Security
#endif

/// An error answer from the platform (RFC 9457 Problem Details).
public struct APIError: Error, Sendable, CustomStringConvertible {
    public let status: Int
    public let problem: Problem?

    public var description: String { "HTTP \(status) \(problem?.code ?? ""): \(problem?.detail ?? problem?.title ?? "")" }

    /// What to show a person.
    public var message: String { problem?.detail ?? problem?.title ?? "Erro \(status)" }

    /// The platform wants this device's attestation with the login (an owner-added phone).
    public var attestationRequired: Bool { status == 401 && (problem?.detail ?? "").contains("attestation_required") }

    /// The platform takes this iPhone's logins only signed by the key Apple attested, and this one was not.
    public var attestationLost: Bool { status == 403 && problem?.code == "assertion_invalid" }

    /// This phone is not on the merchant's device list: not added yet, or removed from it.
    public var deviceNotListed: Bool { status == 401 && (problem?.detail ?? "").contains("not an active device") }

    /// Operations stopped this version of the app: it has to be updated (AppVersion).
    public var updateRequired: Bool { status == 403 && problem?.code == "app_update_required" }

    /// Operations turned card sales off in this version of the app or of its reader (AppVersion).
    public var cardsOff: Bool { status == 403 && problem?.code == "card_version_blocked" }

    /// The platform is still working on this same request, sent before.
    public var inProgress: Bool { status == 409 && problem?.code == "idempotency_in_progress" }

    /// The platform says no to the request itself: nothing was done, and the next one is another request.
    public var refusal: Bool { (400..<500).contains(status) && !Self.noAnswer.contains(status) && !inProgress }

    /// Refusals that say nothing of an earlier attempt: a session to renew, a version stopped, a wait.
    static let noAnswer: Set<Int> = [401, 403, 408, 429]

    /// The platform itself answered. An error of its own says that it is there; a gateway's does not.
    var fromPlatform: Bool { status < 500 || problem != nil }
}

/// Refuses redirects (a session token must never follow a 3xx to another host) and, with
/// pins, accepts the pinned host only when a pinned key is in its trusted chain.
private final class SessionDelegate: NSObject, URLSessionTaskDelegate, Sendable {
    let pins: CertificatePins?

    init(pins: CertificatePins?) { self.pins = pins }

    func urlSession(_ session: URLSession, task: URLSessionTask, willPerformHTTPRedirection response: HTTPURLResponse,
                    newRequest request: URLRequest, completionHandler: @escaping @Sendable (URLRequest?) -> Void) {
        completionHandler(nil)
    }

    #if canImport(Security)
    func urlSession(_ session: URLSession, didReceive challenge: URLAuthenticationChallenge,
                    completionHandler: @escaping @Sendable (URLSession.AuthChallengeDisposition, URLCredential?) -> Void) {
        guard let pins, challenge.protectionSpace.authenticationMethod == NSURLAuthenticationMethodServerTrust,
              challenge.protectionSpace.host == pins.host, let trust = challenge.protectionSpace.serverTrust else {
            return completionHandler(.performDefaultHandling, nil)
        }
        // The chain must first be trusted as usual; pinning only narrows it.
        guard SecTrustEvaluateWithError(trust, nil), let chain = SecTrustCopyCertificateChain(trust) as? [SecCertificate] else {
            return completionHandler(.cancelAuthenticationChallenge, nil)
        }
        for cert in chain {
            guard let key = SecCertificateCopyKey(cert), let attrs = SecKeyCopyAttributes(key) as? [String: Any],
                  let external = SecKeyCopyExternalRepresentation(key, nil) as Data? else { continue }
            let type: CertificatePins.KeyType = (attrs[kSecAttrKeyType as String] as? String) == (kSecAttrKeyTypeRSA as String) ? .rsa : .ec
            let bits = (attrs[kSecAttrKeySizeInBits as String] as? Int) ?? 0
            if let pin = CertificatePins.pin(keyType: type, bits: bits, external: external), pins.pins.contains(pin) {
                return completionHandler(.useCredential, URLCredential(trust: trust))
            }
        }
        completionHandler(.cancelAuthenticationChallenge, nil)
    }
    #endif
}

/// The platform's merchant-app API (docs/02 §3.2, §8.2). Enrollment uses a single-use code,
/// login a NIP-98 event signed by the device key, and every later call a session token bound
/// to the Secure Enclave DPoP key. The app never holds an API key.
public final class GoonersPayAPI: Sendable {
    public let baseURL: String
    private let session: URLSession
    private let clock: @Sendable () -> Int64
    /// What this phone runs, for the platform's kill switch.
    private let version: AppVersion?
    /// Hears whether the platform answers.
    private let reach: Reach?

    public init(baseURL: String, session: URLSession? = nil, clock: @escaping @Sendable () -> Int64 = { Int64(Date().timeIntervalSince1970) },
                pins: CertificatePins? = nil, version: AppVersion? = nil, reach: Reach? = nil) {
        self.version = version
        self.reach = reach
        self.baseURL = baseURL.hasSuffix("/") ? String(baseURL.dropLast()) : baseURL
        self.clock = clock
        if let session {
            self.session = session
        } else {
            let config = URLSessionConfiguration.ephemeral // no cookies, no cache on disk
            config.timeoutIntervalForRequest = 30 // a card authorization may take the host's full timeout
            config.httpShouldSetCookies = false
            config.urlCache = nil
            self.session = URLSession(configuration: config, delegate: SessionDelegate(pins: pins), delegateQueue: nil)
        }
    }

    static let encoder: JSONEncoder = {
        let e = JSONEncoder()
        e.keyEncodingStrategy = .convertToSnakeCase
        e.outputFormatting = .sortedKeys // the same request is the same bytes, which its Idempotency-Key covers
        return e
    }()

    static let decoder: JSONDecoder = {
        let d = JSONDecoder()
        d.keyDecodingStrategy = .convertFromSnakeCase
        return d
    }()

    static let idempotencyKey = "Idempotency-Key"
    static let stepUp = "Step-Up"

    /// How long somebody at the counter waits for an answer the sale can do without.
    public static let answerTime = Duration.seconds(8)

    /// How long the app waits for its login before it opens without one (docs/05 §2.5).
    public static let loginTime = Duration.seconds(15)

    /// Sends a request to the platform or, with `link`, to the terminal host.
    func send<T: Decodable>(_ method: String, _ path: String, body: Data?, headers: [String: String], via link: TerminalLink? = nil,
                            within limit: Duration? = nil) async throws -> T {
        guard let url = URL(string: (link?.url ?? baseURL) + path) else { throw URLError(.badURL) }
        var req = URLRequest(url: url)
        req.httpMethod = method
        req.httpBody = body
        if body != nil { req.setValue("application/json", forHTTPHeaderField: "Content-Type") }
        if method == "POST" { req.setValue(UUID().uuidString.lowercased(), forHTTPHeaderField: Self.idempotencyKey) } // unless headers has one
        for (k, v) in headers { req.setValue(v, forHTTPHeaderField: k) }
        if let version { req.setValue(await version.running(), forHTTPHeaderField: AppVersion.header) }
        let data: Data, response: URLResponse
        do {
            (data, response) = if let link { try await link.transport(req) } else { try await answer(to: req, within: limit) }
        } catch {
            if !Task.isCancelled { await reach?.heard(false) } // canceled: nobody waits for it any more, which says nothing of the platform
            throw error
        }
        guard let http = response as? HTTPURLResponse else { throw URLError(.badServerResponse) }
        guard (200..<300).contains(http.statusCode) else {
            let e = APIError(status: http.statusCode, problem: try? Self.decoder.decode(Problem.self, from: data))
            await reach?.heard(e.fromPlatform)
            await version?.refused(e)
            throw e
        }
        await reach?.heard(true)
        guard let out = try? Self.decoder.decode(T.self, from: data.isEmpty ? Data("{}".utf8) : data) else { // empty: done, and nothing to say about it
            throw URLError(.cannotParseResponse) // it says as little as none: what was done is to be asked again
        }
        return out
    }

    /// With a limit, a request that has no answer after so long fails as one without a connection does.
    private func answer(to req: URLRequest, within limit: Duration?) async throws -> (Data, URLResponse) {
        guard let limit else { return try await session.data(for: req) }
        return try await withThrowingTaskGroup(of: (Data, URLResponse).self) { race in
            race.addTask { [session] in try await session.data(for: req) }
            race.addTask {
                try await Task.sleep(for: limit)
                throw URLError(.timedOut)
            }
            defer { race.cancelAll() }
            return try await race.next()!
        }
    }

    /// Asks whether the platform is there at all: without a session, and so without anybody's face.
    public func reachable() async -> Bool {
        do {
            let _: JSONValue = try await send("GET", "/healthz", body: nil, headers: [:], within: Self.answerTime)
            return true
        } catch {
            return (error as? APIError)?.fromPlatform ?? ((error as? URLError)?.code == .cannotParseResponse) // any answer will do
        }
    }

    // MARK: enrollment and login (no session yet)

    public func lookupEnrollment(code: String) async throws -> Enrollment {
        try await send("GET", "/v1/enrollment", body: nil, headers: ["Authorization": "Enrollment \(code)"])
    }

    public func enroll(code: String, _ body: DeviceCreate) async throws -> Device {
        try await send("POST", "/v1/enrollment", body: Self.encoder.encode(body), headers: ["Authorization": "Enrollment \(code)"])
    }

    /// POST /v1/auth/nostr: the body is sent exactly as its hash was signed, by the device key and,
    /// with `signer`, by the key App Attest attested. While it is unlocked the device key also vouches
    /// for `me`, this app among the shop's phones (docs/03 §4.6).
    public func login(device: NostrKeys, dpop: P256Signer, deviceID: String? = nil, attestation: [String: String]? = nil,
                      signer: AppAttest.Signer? = nil, within limit: Duration? = nil, me: MessageIdentity? = nil) async throws -> Session {
        let vouched = try me?.vouch(device, now: clock())
        let body = try Self.encoder.encode(LoginBody(dpopJwk: dpop.publicJWK, deviceId: deviceID, attestation: attestation, messageKey: vouched?.key))
        let event = try NIP98.event(keys: device, method: "POST", url: baseURL + "/v1/auth/nostr", body: body, createdAt: clock())
        var headers = try await AppAttest.headers(signer, over: body)
        headers["Authorization"] = NIP98.header(event)
        let session: Session = try await send("POST", "/v1/auth/nostr", body: body, headers: headers, within: limit)
        await version?.loggedIn(session)
        if let vouched { me?.accepted(vouched) }
        return session
    }

    /// Renews a terminal's certificate over its mutual-TLS link (docs/02 §8). The certificate it
    /// holds keeps working until it first presents the new one.
    public func renewTerminal(_ link: TerminalLink, terminalID: String, _ req: CertificateRequest) async throws -> Terminal {
        try await send("POST", "/v1/terminals/\(terminalID)/certificate", body: Self.encoder.encode(req), headers: [:], via: link)
    }

    /// A logged-in device. The device key is asked for only to sign a login and wiped right
    /// after, so between logins it stays wrapped behind the user's biometrics (docs/05 §3.6).
    /// `signer` signs logins and card sales with the App Attest key. `onKey` runs while the device
    /// key is unwrapped for a login, whatever comes of that: it signs pending journal entries.
    /// `terminal` gives the terminal host once the terminal holds its certificate: card sales go there.
    /// Each login vouches anew for `me`, this app among the shop's phones.
    public func authed(deviceKey: @escaping @Sendable () async throws -> NostrKeys, dpop: P256Signer, session: Session, signer: AppAttest.Signer? = nil,
                       onKey: @escaping @Sendable (NostrKeys) -> Void = { _ in },
                       terminal: @escaping @Sendable () -> TerminalLink? = { nil }, me: MessageIdentity? = nil) -> Authed {
        Authed(api: self, deviceKey: deviceKey, dpop: dpop, session: session, signer: signer, now: clock, onKey: onKey, terminal: terminal, me: me)
    }

    /// A device session that logs in again when it expires or is refused.
    public actor Authed {
        private let api: GoonersPayAPI
        private let deviceKey: @Sendable () async throws -> NostrKeys
        private let dpop: P256Signer
        private let now: @Sendable () -> Int64
        private let onKey: @Sendable (NostrKeys) -> Void
        private let terminal: @Sendable () -> TerminalLink?
        public private(set) var session: Session
        private var expiresAt: Int64
        private var renewing: Task<Session, Error>?
        private let signer: AppAttest.Signer?
        private let me: MessageIdentity?
        private var lastSigned: Task<Void, Never>?

        init(api: GoonersPayAPI, deviceKey: @escaping @Sendable () async throws -> NostrKeys, dpop: P256Signer, session: Session, signer: AppAttest.Signer?,
             now: @escaping @Sendable () -> Int64, onKey: @escaping @Sendable (NostrKeys) -> Void,
             terminal: @escaping @Sendable () -> TerminalLink? = { nil }, me: MessageIdentity? = nil) {
            self.api = api
            self.me = me
            self.onKey = onKey
            self.terminal = terminal
            self.deviceKey = deviceKey
            self.dpop = dpop
            self.session = session
            self.signer = signer
            self.now = now
            expiresAt = now() + session.expiresIn
        }

        /// The session is good: a call now does not ask for the device key, nor for the face that unlocks it.
        public var live: Bool { now() < expiresAt - 30 }

        private func current(within limit: Duration?) async throws -> Session {
            if live { return session }
            if let r = renewing { return try await r.value } // one login, however many calls wait for it
            let (api, deviceKey, dpop, deviceID, signer, onKey, me) = (api, deviceKey, dpop, session.deviceId, signer, onKey, me)
            let task = Task<Session, Error> {
                let key = try await deviceKey()
                defer { key.wipe() }
                onKey(key)
                return try await inTurn { try await api.login(device: key, dpop: dpop, deviceID: deviceID, signer: signer, within: limit, me: me) }
            }
            renewing = task
            defer { renewing = nil }
            let s = try await task.value
            session = s
            expiresAt = now() + s.expiresIn
            return s
        }

        /// App Attest's counter only goes up, and the platform refuses one below the last it saw:
        /// each request it signs waits for the one before, so none overtakes another.
        private func inTurn<T: Sendable>(_ request: @escaping @Sendable () async throws -> T) async throws -> T {
            guard signer != nil else { return try await request() }
            let before = lastSigned
            let task = Task {
                await before?.value
                try Task.checkCancellation()
                return try await request()
            }
            lastSigned = Task { _ = await task.result }
            return try await withTaskCancellationHandler { try await task.value } onCancel: { task.cancel() }
        }

        private func withSession<T>(within limit: Duration? = nil, _ request: (Session) async throws -> T) async throws -> T {
            do {
                return try await request(current(within: limit))
            } catch let e as APIError where e.status == 401 {
                expiresAt = 0 // the session was revoked or expired early: log in again once
                return try await request(current(within: limit))
            }
        }

        /// The session's token, and proof that this phone holds its key.
        private func credentials(_ s: Session, _ method: String, _ path: String) throws -> [String: String] {
            let proof = try DPoP.proof(signer: dpop, method: method, url: api.baseURL + path, accessToken: s.sessionToken, now: now())
            return ["Authorization": "DPoP \(s.sessionToken)", "DPoP": proof]
        }

        private func call<T: Decodable>(_ method: String, _ path: String, body: Data? = nil, headers: [String: String] = [:],
                                        within limit: Duration? = nil, present: Bool = false) async throws -> T {
            try await withSession(within: limit) { s in
                var headers = headers
                if present { headers[GoonersPayAPI.stepUp] = try await stepUp(method, path, body, headers[GoonersPayAPI.idempotencyKey] ?? "") }
                return try await api.send(method, path, body: body, headers: headers.merging(credentials(s, method, path)) { _, auth in auth }, within: limit)
            }
        }

        /// Shows the platform that somebody is at the phone: the device key, which a face has just
        /// unlocked, signs this very request (docs/02 §3.2). Good for a minute, so signed anew each time.
        private func stepUp(_ method: String, _ path: String, _ body: Data?, _ idempotencyKey: String) async throws -> String {
            let key = try await deviceKey()
            defer { key.wipe() }
            return NIP98.header(try NIP98.event(keys: key, method: method, url: api.baseURL + path, body: body ?? Data(), createdAt: now(), idempotencyKey: idempotencyKey))
        }

        /// The key of each `once` that has no answer yet, by its path and body.
        private var unanswered: [String: String] = [:]

        /// A POST that moves money. While its answer is missing, asking again is the same request
        /// to the platform, under the same Idempotency-Key: it is done once (docs/02 §1.4). With
        /// `present`, somebody has just confirmed it and the phone says so (stepUp).
        private func once<T: Decodable>(_ path: String, body: Data? = nil, within limit: Duration? = nil, present: Bool = false) async throws -> T {
            let request = path + "\n" + String(decoding: body ?? Data(), as: UTF8.self)
            let key = unanswered[request] ?? UUID().uuidString.lowercased()
            unanswered[request] = key
            var answered = false
            defer { if answered, unanswered[request] == key { unanswered[request] = nil } }
            do {
                let out: T = try await call("POST", path, body: body, headers: [GoonersPayAPI.idempotencyKey: key], within: limit, present: present)
                answered = true
                return out
            } catch let e as APIError {
                // A refusal is an answer, unless it is about the phone or the moment and not the request.
                answered = e.refusal
                throw e
            }
        }

        private func encode<B: Encodable>(_ b: B) throws -> Data { try GoonersPayAPI.encoder.encode(b) }

        public func merchant() async throws -> Merchant { try await call("GET", "/v1/merchants/\(session.merchantId)") }

        /// With `limit`, a request that has no answer after so long fails as one without a connection does.
        public func createIntent(_ req: IntentCreate, within limit: Duration? = nil) async throws -> PaymentIntent {
            try await call("POST", "/v1/payment-intents", body: encode(req), within: limit)
        }

        public func intent(_ id: String) async throws -> PaymentIntent { try await call("GET", "/v1/payment-intents/\(id)") }

        /// What the shop's static Pix codes are made of (docs/02 §8.9), for sales while the platform
        /// cannot be reached: its answer, or `kept` without one. Nil once it says that there are none.
        public func pixCode(kept: PixCode?) async -> PixCode? {
            do {
                return try await call("GET", "/v1/merchants/\(session.merchantId)/pix-code")
            } catch let e as APIError {
                return APIError.noAnswer.contains(e.status) || (e.status >= 500 && e.problem?.code != "not_configured") ? kept : nil
            } catch {
                return kept
            }
        }

        /// The payments a static code brought, the newest first.
        public func paid(with txid: String) async throws -> [PaymentIntent] {
            let page: PaymentIntents = try await call("GET", "/v1/payment-intents?txid=\(txid)")
            return page.data
        }

        /// A page of a Brasília day's payments, the newest first; `after` is the last one of the page before.
        func payments(on date: String, after: String? = nil) async throws -> PaymentIntents {
            try await call("GET", "/v1/payment-intents?from=\(date)&to=\(date)&limit=100" + (after.map { "&starting_after=\($0)" } ?? ""))
        }

        public func confirmPix(_ id: String, within limit: Duration? = nil) async throws -> PaymentIntent {
            try await once("/v1/payment-intents/\(id)/confirm", body: Data(#"{"payment_method_type":"pix"}"#.utf8), within: limit)
        }

        public func cancel(_ id: String) async throws -> PaymentIntent { try await once("/v1/payment-intents/\(id)/cancel") }

        public func confirmCrypto(_ id: String, asset: String, network: String) async throws -> PaymentIntent {
            try await once("/v1/payment-intents/\(id)/confirm", body: encode(CryptoConfirm(asset: asset, network: network)))
        }

        /// Gives a captured sale back to the payer, all that is left of it ("Cancelar venda").
        public func refund(_ intentID: String) async throws -> Refund {
            try await once("/v1/refunds", body: encode(RefundCreate(paymentIntentId: intentID)))
        }

        /// The sandbox only: the customer's transfer arrives.
        /// Pays a sandbox crypto charge; from is the wallet it comes from (the sandbox's sanctioned
        /// test address shows a payment held for compliance).
        public func simulateCryptoPayment(_ id: String, from: String? = nil) async throws -> PaymentIntent {
            let body = try from.map { try JSONSerialization.data(withJSONObject: ["from": $0]) }
            return try await call("POST", "/v1/sandbox/crypto/payments/\(id)", body: body)
        }

        public func holdings() async throws -> Holdings { try await call("GET", "/v1/holdings") }

        public func internationalAccounts() async throws -> InternationalAccounts { try await call("GET", "/v1/international/accounts") }

        public func portfolio() async throws -> Portfolio { try await call("GET", "/v1/investments/positions") }

        /// A ticker's last price, and what buying or selling so many would come to.
        public func instrument(_ ticker: String, side: String, quantity: Int64) async throws -> InstrumentQuote {
            try await call("GET", "/v1/investments/quotes/\(ticker)?side=\(side)&quantity=\(quantity)")
        }

        /// The merchant's investor profile; nil while nobody has answered the questions.
        public func investorProfile() async throws -> InvestorProfile? {
            do {
                return try await call("GET", "/v1/investments/profile")
            } catch let e as APIError where e.status == 404 {
                return nil
            }
        }

        public func answerSuitability(_ answers: SuitabilityAnswers) async throws -> InvestorProfile {
            try await call("PUT", "/v1/investments/profile", body: encode(ProfileUpdate(answers: answers)))
        }

        /// An order at B3. Asked for again with the same key, it is the same order (docs/02 §1.4).
        public func invest(_ order: InvestmentRequest, key: String) async throws -> InvestmentOrder {
            try await call("POST", "/v1/investments/orders", body: encode(order), headers: [GoonersPayAPI.idempotencyKey: key])
        }

        public func quoteConversion(_ req: ConversionRequest) async throws -> Conversion {
            try await call("POST", "/v1/conversions", body: encode(req))
        }

        public func executeConversion(_ id: String) async throws -> Conversion { try await once("/v1/conversions/\(id)/execute") }

        public func conversion(_ id: String) async throws -> Conversion { try await call("GET", "/v1/conversions/\(id)") }

        public func authorize(_ req: TerminalAuthorization) async throws -> TerminalResult {
            let (api, signer, path, body) = (api, signer, "/v1/terminal/authorizations", try encode(req))
            @Sendable func sell(_ headers: [String: String], via link: TerminalLink?) async throws -> TerminalResult {
                let signed = try await AppAttest.headers(signer, over: body)
                return try await api.send("POST", path, body: body, headers: headers.merging(signed) { auth, _ in auth }, via: link)
            }
            // With its certificate the terminal speaks for itself: no session on the terminal host.
            if let link = terminal() { return try await inTurn { try await sell([:], via: link) } }
            return try await withSession { s in
                let headers = try credentials(s, "POST", path)
                return try await inTurn { try await sell(headers, via: nil) }
            }
        }

        /// The first certificate of this device's terminal (docs/02 §8), asked with the session.
        /// Later ones are renewals over mutual TLS (GoonersPayAPI.renewTerminal).
        public func certifyTerminal(_ req: CertificateRequest) async throws -> Terminal {
            guard let id = session.terminalId else { throw TerminalCertificate.Failure.noTerminal }
            return try await call("POST", "/v1/terminals/\(id)/certificate", body: encode(req))
        }

        public func balance() async throws -> Balance { try await call("GET", "/v1/accounts/\(session.accountId)/balance") }

        /// The day at a glance (docs/02 §8.5): today in Brasília, or `date` as YYYY-MM-DD.
        public func daySummary(date: String? = nil) async throws -> DaySummary {
            try await call("GET", "/v1/merchants/\(session.merchantId)/summary" + (date.map { "?date=\($0)" } ?? ""))
        }

        /// Sales by day from one Brasília day to another (docs/02 §8.6); the last 30 days by default.
        public func periodSummary(from: String? = nil, to: String? = nil) async throws -> PeriodSummary {
            let q = [from.map { "from=\($0)" }, to.map { "to=\($0)" }].compactMap { $0 }.joined(separator: "&")
            return try await call("GET", "/v1/merchants/\(session.merchantId)/summary/period" + (q.isEmpty ? "" : "?\(q)"))
        }

        public func entries(limit: Int = 20) async throws -> Entries {
            try await call("GET", "/v1/accounts/\(session.accountId)/entries?limit=\(limit)")
        }

        public func quote(amount: Int64, destination: PixDestination) async throws -> Quote {
            try await call("POST", "/v1/payouts/quotes", body: encode(QuoteRequest(accountId: session.accountId, amount: amount, destination: destination)))
        }

        /// Sends the quoted payout, once somebody confirmed it on the phone.
        public func payout(quoteID: String) async throws -> Payout {
            try await once("/v1/payouts", body: encode(PayoutRequest(quoteId: quoteID)), present: true)
        }

        /// What became of a payout.
        public func payoutNow(_ id: String) async throws -> Payout { try await call("GET", "/v1/payouts/\(id)") }

        /// The merchant's standing payout, or the last one it had; nil when it never had one.
        public func standingPayout() async throws -> PayoutSchedule? {
            let l: PayoutSchedules = try await call("GET", "/v1/payout-schedules?limit=1")
            return l.data.first
        }

        /// Has the balance paid out by itself from now on, once somebody confirmed it on the phone. It takes the place of the one before.
        public func schedulePayouts(_ terms: PayoutTerms) async throws -> PayoutSchedule {
            var terms = terms
            terms.accountId = session.accountId
            return try await once("/v1/payout-schedules", body: encode(terms), present: true)
        }

        /// Ends a standing payout. The money stays in the balance, so nobody has to confirm it.
        public func stopStandingPayout(_ id: String) async throws -> PayoutSchedule { try await once("/v1/payout-schedules/\(id)/cancel") }

        /// The shop's payment links, the newest first, and those after `cursor` (docs/02 §4.8).
        public func paymentLinks(after cursor: String? = nil) async throws -> PaymentLinks {
            try await call("GET", "/v1/payment-links?limit=5" + (cursor.map { "&starting_after=\($0)" } ?? ""))
        }

        public func paymentLink(_ id: String) async throws -> PaymentLink { try await call("GET", "/v1/payment-links/\(id)") }

        public func createLink(_ link: LinkCreate) async throws -> PaymentLink { try await once("/v1/payment-links", body: encode(link)) }

        public func closeLink(_ id: String) async throws -> PaymentLink { try await once("/v1/payment-links/\(id)/close") }

        /// Hands in a link as this phone's key signed it. The same again changes nothing.
        public func signLink(_ id: String, _ signed: NostrEvent) async throws -> PaymentLink {
            try await call("PUT", "/v1/payment-links/\(id)/event", body: encode(signed))
        }

        /// What the shop shows of itself (docs/02 §8.11).
        public func publicProfile() async throws -> PublicProfile { try await call("GET", "/v1/merchants/\(session.merchantId)/public-profile") }

        public func choosePublicName(_ name: String) async throws -> PublicProfile { try await changeProfile(PublicProfileUpdate(name: name)) }

        /// Publishes the profile as the root key signed it.
        public func publishProfile(_ signed: NostrEvent) async throws -> PublicProfile { try await changeProfile(PublicProfileUpdate(event: signed)) }

        private func changeProfile(_ to: PublicProfileUpdate) async throws -> PublicProfile {
            try await call("PUT", "/v1/merchants/\(session.merchantId)/public-profile", body: encode(to))
        }

        /// The platform stops answering for the shop's address in Nostr apps. The name and the links stay.
        public func withdrawProfile() async throws {
            let _: JSONValue = try await call("DELETE", "/v1/merchants/\(session.merchantId)/public-profile")
        }

        public func uploadJournal(_ entries: [NostrEvent]) async throws -> JournalStatus {
            try await call("POST", "/v1/terminal/journal", body: encode(JournalUpload(entries: entries)))
        }

        public func journalState() async throws -> JournalStatus { try await call("GET", "/v1/terminal/journal") }

        /// The merchant's daily statements, newest day first (docs/03 §6).
        public func settlements(limit: Int = 30) async throws -> Settlements { try await call("GET", "/v1/settlements?limit=\(limit)") }

        /// The signed kind 7713 statement of a settlement.
        public func statement(_ settlementId: String) async throws -> NostrEvent { try await call("GET", "/v1/settlements/\(settlementId)/statement") }

        /// A receipt's inclusion proof in its statement and the statement's in the public root.
        public func proof(_ settlementId: String, receipt: String) async throws -> InclusionProof {
            try await call("GET", "/v1/settlements/\(settlementId)/proofs/\(receipt)")
        }

        /// The day's public transparency root (kind 7715). Public: anyone can fetch it.
        public func transparencyRoot(_ date: String) async throws -> TransparencyRoot { try await call("GET", "/v1/transparency/\(date)") }

        /// Uploads the journal's signed entries; nil when there was nothing to send.
        @discardableResult
        public func syncJournal(_ journal: Journal) async throws -> JournalStatus? {
            let entries = journal.toUpload()
            if entries.isEmpty { return nil }
            let status = try await uploadJournal(entries)
            try? journal.record(sent: entries, status: status) // unrecorded, they are sent again
            return status
        }

        public func createEnrollmentCode() async throws -> EnrollmentCode {
            try await call("POST", "/v1/merchants/\(session.merchantId)/enrollment-codes")
        }

        public func registerDevice(_ body: DeviceCreate) async throws -> Device {
            try await call("POST", "/v1/merchants/\(session.merchantId)/devices", body: encode(body))
        }

        /// The shop's phones: the ones that sell, then the last ones stopped (docs/02 §8.10).
        public func devices() async throws -> [Device] {
            let out: Devices = try await call("GET", "/v1/merchants/\(session.merchantId)/devices")
            return out.data
        }

        /// Stops another phone of the shop at once, as somebody confirmed on this one. Payouts then wait for the owner.
        public func stopDevice(_ id: String, reason: String) async throws -> Device { try await stop(id, reason, present: true) }

        /// This phone leaves the shop, before its keys are erased.
        @discardableResult
        public func leave() async throws -> Device { try await stop(session.deviceId, "desparear", within: GoonersPayAPI.answerTime) }

        private func stop(_ id: String, _ reason: String, within limit: Duration? = nil, present: Bool = false) async throws -> Device {
            try await once("/v1/merchants/\(session.merchantId)/devices/\(id)/revoke", body: encode(StopRequest(reason: reason)), within: limit, present: present)
        }
    }
}
