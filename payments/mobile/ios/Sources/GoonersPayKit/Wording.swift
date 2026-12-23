import Foundation

/// The words the apps use for money (docs/06 §6): time instead of jargon, the ledger in the
/// merchant's terms, and errors that say what happened, what it means for the money and what
/// to do next. The Android core has the same table (Wording.kt); the tests hold both to it.
public enum Wording {
    private static let brasilia = TimeZone(identifier: "America/Sao_Paulo")!

    /// The calendar day in Brasília of a date.
    public static func today(_ now: Date = Date()) -> DateComponents {
        var cal = Calendar(identifier: .gregorian)
        cal.timeZone = brasilia
        return cal.dateComponents([.year, .month, .day], from: now)
    }

    /// That day as the API writes it: "2026-11-28".
    public static func isoDay(_ now: Date = Date()) -> String { iso(today(now)) }

    private static func iso(_ d: DateComponents) -> String { String(format: "%04d-%02d-%02d", d.year ?? 0, d.month ?? 0, d.day ?? 0) }

    /// "hoje", "amanhã", "ontem", "28/11", or "28/11/2027" outside this year, for "2026-11-28".
    public static func day(_ iso: String, today: DateComponents) -> String {
        let p = iso.prefix(10).split(separator: "-").compactMap { Int($0) }
        guard p.count == 3, let ty = today.year, let tm = today.month, let td = today.day else { return iso }
        var cal = Calendar(identifier: .gregorian)
        cal.timeZone = TimeZone(identifier: "UTC")!
        guard let d = cal.date(from: DateComponents(year: p[0], month: p[1], day: p[2])),
              let t = cal.date(from: DateComponents(year: ty, month: tm, day: td)) else { return iso }
        switch cal.dateComponents([.day], from: t, to: d).day {
        case 0: return "hoje"
        case 1: return "amanhã"
        case -1: return "ontem"
        default:
            let dm = String(format: "%02d/%02d", p[2], p[1])
            return p[0] == ty ? dm : dm + "/\(p[0])"
        }
    }

    private static let entries: [String: String] = [
        "card_capture": "Venda no cartão", "card_capture_reversal": "Venda no cartão desfeita", "pix_received": "Pix recebido",
        "refund": "Estorno", "refund_returned": "Estorno devolvido", "pix_refund_send": "Estorno por Pix", "pix_refund_confirm": "Estorno por Pix confirmado",
        "pix_refund_returned": "Estorno por Pix devolvido", "pix_med_return": "Devolução Pix (MED)", "chargeback": "Contestação",
        "chargeback_won": "Contestação ganha", "payout_send": "Saque por Pix", "payout_confirm": "Saque confirmado",
        "payout_returned": "Saque devolvido", "scheme_settlement": "Liquidação da bandeira", "crypto_settle": "Pagamento em cripto",
        "crypto_deposit": "Depósito em cripto", "crypto_sale": "Venda de cripto", "crypto_withdrawal": "Envio de cripto",
        "crypto_withdrawal_reversed": "Envio de cripto devolvido", "conversion": "Conversão", "conversion_reversed": "Devolução de conversão", "fx_credit": "Recebido do exterior",
        "international_payout": "Pagamento no exterior", "international_payout_reversed": "Pagamento no exterior devolvido",
        "investment_buy": "Compra na B3", "investment_reversed": "Devolução de compra na B3", "investment_settlement": "Liquidação na B3",
        "instant_release": "Venda liberada na hora", "scheduled_release": "Venda liberada na data", "transfer": "Transferência",
        "reserve_release": "Reserva de garantia devolvida", "shortfall_recovery": "Valor em aberto quitado",
        "suspense_allocation": "Acerto de conciliação",
    ]

    /// A ledger entry's type in the merchant's words; an unknown type reads as its code.
    public static func entry(_ type: String) -> String { entries[type] ?? type.replacingOccurrences(of: "_", with: " ") }

    private static let adjustments: [String: String] = [
        "refund": "Estorno", "reversal": "Venda cancelada", "med_return": "Devolução Pix (MED)", "chargeback": "Contestação",
        "chargeback_reversed": "Contestação ganha",
    ]

    /// What a daily statement calls money of a sale that went back, or came back (docs/03 §6.2).
    public static func adjustment(_ type: String) -> String { adjustments[type] ?? type.replacingOccurrences(of: "_", with: " ") }

    /// Why an approved sale pays less, or later, than usual (docs/07 §1.4); nil when it does not.
    public static func saleNote(reserve: Int64, limited: Bool) -> String? {
        if limited { return "Seu limite de antecipação está em uso. O valor entra na data normal, sem tarifa de antecipação." }
        return reserve > 0 ? "Mais \(Money(reserve).format()) na reserva de garantia. Em Dinheiro você vê quando ela volta." : nil
    }

    /// What the rolling reserve is for, beside its amount.
    public static let reserve = "Parte de cada antecipação fica guardada para cobrir contestações e volta para o saldo nestas datas:"

    /// What a phone that lost its place on the merchant's list says at login.
    public static let removed = "Este aparelho não está na lista da loja. Peça ao dono para adicioná-lo, ou cancele o pareamento e use um código novo."

    /// The key Apple attested is gone from this iPhone, so the platform takes none of its logins (docs/05 §3.6).
    public static let attestationLost = "Este iPhone perdeu a chave que prova que o app é o original. Suas vendas e seu dinheiro estão guardados. Peça ao dono para remover e adicionar este aparelho de novo, ou cancele o pareamento e use um código novo."

    /// The app was deleted and installed again: it pairs as a new phone.
    public static let reinstalled = "O app foi reinstalado, e este iPhone precisa ser pareado de novo com um código novo."
    public static let reinstalledOwner = "O app foi reinstalado, e este iPhone precisa ser pareado de novo. Confira a chave da loja no papel: ela sai deste aparelho, e você vai digitá-la depois do código novo."

    /// Operations stopped this version of the app, or its card sales (docs/05 §2.4).
    public static let update = "Esta versão do goonersPAY foi desligada por segurança. Seu dinheiro, suas vendas e as chaves da loja continuam guardados. Atualize o app para voltar a vender."
    public static let updateSale = "Esta versão do app foi desligada por segurança. Nenhum valor foi cobrado. Atualize o app para continuar vendendo."
    public static let cardsOff = "O cartão está desligado nesta versão do app, por segurança. Receba por Pix e atualize o app para voltar a aceitar cartão."
    public static let cardsOffSale = "O cartão foi desligado nesta versão do app, por segurança. Nenhum valor foi cobrado. Receba por Pix e atualize o app."

    /// A sale whose answer never came (docs/05 §3.3): first a check, then the truth that nobody knows yet.
    public static let checking = "A resposta não chegou. O app está conferindo se a venda passou."
    public static let unanswered = "Ainda não se sabe se esta venda passou. Não cobre de novo sem conferir. O app continua tentando e avisa no teclado."
    public static let notSent = "A venda não chegou à goonersPAY. Nenhum valor foi cobrado. Tente de novo."

    /// Under a QR code while there is no connection.
    public static let qrOffline = "Sem resposta da goonersPAY. O cliente pode pagar mesmo assim; a tela muda quando a conexão voltar."

    /// The phone cannot reach the platform (docs/05 §2.5): what goes on without it, and how to come back.
    public static func offline(pix: Bool) -> String {
        pix ? "Sem resposta da goonersPAY. O cartão precisa da internet; Pix e dinheiro continuam."
            : "Sem resposta da goonersPAY. Cartão e Pix precisam da internet; dinheiro continua."
    }
    public static let backOnline = "A goonersPAY voltou a responder. Conecte para vender no cartão e ver seu dinheiro."
    public static let stillOffline = "Ainda sem resposta da goonersPAY. Confira a internet deste celular."
    public static let offlineSheet = "O cartão precisa da internet. Para conectar, volte ao teclado."
    public static let noSession = "Sem conexão com a goonersPAY. Toque em Conectar e tente de novo."

    /// Pix by a static code, made on the phone (docs/02 §4.4): on screen, then on the keypad.
    public static let codeCheck = "Este celular não vê o pagamento chegar. Confira no app do banco do cliente, não em foto: Pix feito (agendado não vale), valor certo e hora de agora."
    public static let codeWatched = "A goonersPAY voltou a responder: a tela muda sozinha quando o Pix chegar."
    public static let codeWaiting = "Pix por código, a confirmar. O app avisa aqui quando ele chegar."
    public static let codeMissing = "Este Pix ainda não chegou. O cliente pode ter só agendado o pagamento. O app continua procurando."
    public static let codePaid = "O Pix chegou, e a venda está confirmada."
    public static func codesWaiting(_ n: Int, total: Money) -> String { "\(n) Pix por código a confirmar, \(total.format()) no total. O app avisa aqui quando chegarem." }
    public static func codesPaid(_ n: Int, total: Money) -> String { "\(n) Pix por código chegaram, \(total.format()) no total." }
    public static let codeUnpaid = "Este Pix não chegou em um dia. Nenhum valor entrou por este código. Se o cliente mostrou o comprovante, fale com o suporte."
    /// The code for the shop's counter, as in the console.
    public static let counterCode = "Imprima e deixe no caixa. O cliente digita o valor no app do banco, e cada Pix vira uma venda, aqui e nos outros celulares. "
        + "Confira o valor antes de entregar: quem paga escolhe quanto."
    public static func otherAmount(asked: Money) -> String { "O cliente pagou um valor diferente do pedido, que era \(asked.format())." }

    /// A sale in cash (docs/03 §7.1).
    public static let cashUndone = "Venda em dinheiro desfeita. Devolva o valor ao cliente."
    public static let cashKept = "Não deu para desfazer a venda neste celular. Ela continua anotada."
    public static func undoCash(_ amount: Money, time: String) -> String { "Desfazer a venda de \(amount.format()) em dinheiro, das \(time)? Ela sai do total do dia." }
    public static let cashNotKept = "Não deu para anotar a venda neste celular. Tente de novo."

    /// Before the phone is unpaired: what is lost with its keys. unsent: the cash sales only this phone knows of.
    public static func unpair(owner: Bool, unsent: CashTotal) -> String {
        ["As chaves deste aparelho serão apagadas.",
         owner ? "Sem a chave raiz anotada, você não poderá autorizar novos aparelhos." : nil,
         unsent.sales > 0 ? "Vendas em dinheiro que a goonersPAY ainda não recebeu se perdem: \(Money(unsent.gross).format()). Para guardá-las, conecte antes." : nil]
            .compactMap { $0 }.joined(separator: " ")
    }

    /// A crypto payment the customer has sent, by the step it is at (Attempt.status, docs/02 §11.1).
    public static func arrivingTitle(_ step: String?) -> String { step == "selling" ? "Pagamento recebido" : "Aguardando a rede" }
    public static func arriving(_ step: String?) -> String {
        step == "selling" ? "As moedas chegaram e estão sendo vendidas por reais. A venda entra no saldo assim que terminar."
            : "O pagamento apareceu, e a rede ainda não o confirmou. Entregue o produto só depois da confirmação; em Bitcoin isso pode passar de uma hora."
    }
    public static let arrivingOffline = "Sem resposta da goonersPAY. O pagamento continua em andamento; a tela muda quando a conexão voltar."
    public static let unconfirmed = "A rede não confirmou o pagamento a tempo. Nenhum valor entrou. Faça outra cobrança."
    public static let blocked = "O pagamento não passou na verificação de segurança. Nenhum valor entrou. Fale com o suporte."

    /// What the keypad says of a sale that went on without the cashier; result is its own message, when it has one, step a crypto payment's.
    public static func openSale(card: Bool, givenUp: Bool, approved: Bool, result: String?, step: String? = nil) -> String {
        if approved { return givenUp ? "O cliente pagou depois de você cancelar. Veja a venda para ficar com ela ou devolver o valor." : "A venda foi aprovada." }
        if let result { return result }
        if let step { return arriving(step) }
        return card ? "Ainda sem resposta. O app continua conferindo se a venda passou." : "O QR Code continua valendo. O app avisa aqui se o cliente pagar."
    }

    /// Why the platform took no card for a sale.
    public static func saleRefused(code: String?, detail: String?) -> String {
        if code == "merchant_not_active" { return "A loja não pode vender agora. Nenhum valor foi cobrado. Fale com o suporte." }
        if (detail ?? "").contains("frozen for a risk review") {
            return "Este terminal está parado para uma análise de segurança. Nenhum valor foi cobrado. Receba por Pix e fale com o suporte."
        }
        if code == "integrity_refused" || code == "assertion_invalid" {
            return "Este aparelho não passou na verificação de segurança. Nenhum valor foi cobrado. Receba por Pix e atualize o app pela loja oficial."
        }
        return "A goonersPAY não autorizou agora. Nenhum valor foi cobrado. Tente de novo ou use Pix."
    }

    /// "Cancelar venda" (docs/06 §5): what became of it.
    public static let cancelled = "Venda cancelada. O cliente não será cobrado."
    public static let returnedPix = "Venda cancelada. O valor volta ao cliente por Pix."
    public static let returnedCard = "A venda já era de outro dia, então foi estornada. O valor volta ao cartão do cliente."

    /// Why "Cancelar venda" did not work. status is 0 when no answer came.
    public static func notCancelled(status: Int, code: String?) -> String {
        if status == 0 || status >= 500 || status == 429 || code == "idempotency_in_progress" {
            return "Sem resposta da goonersPAY. Ainda não se sabe se a venda foi cancelada. Tente de novo: ela não é desfeita duas vezes."
        }
        switch code {
        case "app_update_required": return "Esta versão do app foi desligada por segurança. A venda continua valendo. Atualize o app para cancelar."
        case "insufficient_funds": return "O saldo da loja não cobre a devolução. A venda continua valendo. Tente de novo quando entrar dinheiro."
        case "refund_failed": return "O banco recusou a devolução. A venda continua valendo. Tente de novo mais tarde ou fale com o suporte."
        default: return "Esta venda não pode ser cancelada pelo app. Ela continua valendo. Fale com o suporte."
        }
    }

    /// What became of a conversion (docs/09 §2.1).
    public static func conversion(_ x: Conversion) -> String {
        switch x.status {
        case "executed":
            return (x.side == "buy" ? "Comprado: " : "Vendido: ") + "\(x.amount.replacingOccurrences(of: ".", with: ",")) \(x.asset)."
                + (x.partial == true ? " Só esta parte foi negociada; o resto voltou para o saldo." : "")
        case "processing": return "Em processamento: a resposta da corretora ainda não chegou. A quantia fica reservada, e o app avisa aqui. Não peça de novo."
        default: return "A conversão não foi feita. A quantia voltou para o saldo."
        }
    }

    /// An order at B3, in a line (docs/09 §5).
    public static func order(_ o: InvestmentOrder, today: DateComponents) -> String {
        let what = "\(o.side == "buy" ? "Compra" : "Venda") de \(o.quantity) \(o.ticker): "
        return switch o.status {
        case "processing": what + "em processamento"
        case "failed": what + "não executada"
        case "settled": what + "liquidada"
        default: what + "liquida \(day(o.settlesOn ?? "", today: today))"
        }
    }

    /// Whether a date as the API sends it is today or later.
    public static func upcoming(_ iso: String?, today: DateComponents) -> Bool {
        (iso ?? "") >= Self.iso(today)
    }

    /// What became of a payout (docs/02 §7.2).
    public static func payout(_ p: Payout) -> String {
        let amount = Money(p.amount).format()
        switch p.status {
        case "paid": return "Saque de \(amount) enviado."
        case "processing": return "Saque de \(amount) em andamento: a resposta do banco ainda não chegou. O valor fica reservado, e o app avisa aqui. Não peça de novo."
        default: return "O saque de \(amount) não foi feito. O valor voltou para o saldo." + (p.failureDetail.map { " O banco disse: \($0)." } ?? "")
        }
    }

    /// Money waits after the merchant's root key changed, or while it is replaced (docs/03 §4.4).
    private static func frozen(_ detail: String, _ zone: TimeZone) -> String {
        guard let r = detail.range(of: "until "), let word = detail[r.upperBound...].split(separator: " ").first,
              let until = ISO8601DateFormatter().date(from: word.trimmingCharacters(in: CharacterSet(charactersIn: ":,."))) else {
            return "Os saques estão parados enquanto a chave da loja é trocada. As vendas continuam. Fale com o suporte."
        }
        let f = DateFormatter()
        f.locale = Locale(identifier: "pt_BR")
        f.timeZone = zone
        f.dateFormat = "dd/MM 'às' HH:mm"
        return "Os saques voltam em \(f.string(from: until)). A chave da loja foi trocada, e o dinheiro espera um dia por segurança. As vendas continuam."
    }

    /// An API failure as a calm sentence.
    public static func calm(status: Int, detail: String?, zone: TimeZone = .current) -> String {
        let d = detail ?? ""
        if d.contains("payouts are frozen") { return frozen(d, zone) }
        if status == 409, d.contains("root key") {
            return "A chave da loja está sendo trocada. Até lá, só entram aparelhos com o código que o suporte entrega ao dono."
        }
        switch status {
        case 0: return "Sem resposta da goonersPAY. Confira a internet e tente de novo: o mesmo pedido não é feito duas vezes."
        case 401: return "A sessão deste aparelho terminou. Nada mudou. Abra o app de novo."
        case 403: return "Este aparelho não pode fazer isso. Peça ao dono da loja."
        case 410: return "A cotação expirou. O preço anterior não vale mais: peça outra."
        default: break
        }
        if d.contains("within the merchant's limit") {
            return "O valor passa do que pode ser antecipado agora. Nada foi cobrado. Use um valor menor ou espere a data das vendas."
        }
        if d.contains("insufficient funds") || d.contains("holds less than") { return "Saldo insuficiente. Nada foi cobrado. Use um valor menor." }
        if let r = d.range(of: " trades at least ") {
            let least = d[r.upperBound...].replacingOccurrences(of: " and ", with: " e ").replacingOccurrences(of: #"(\d)\.(\d)"#, with: "$1,$2", options: .regularExpression)
            return "Quantia pequena demais. Nada foi cobrado. O mínimo na corretora é \(least)."
        }
        if d.contains("already used") { return "Este pedido já foi feito. Confira o extrato em Dinheiro antes de repetir." }
        if d.contains("still in progress") { return "Este pedido ainda está em andamento. Espere um instante e confira." }
        switch status {
        case 422: return "Algo no pedido não confere: \(d)"
        case 409: return "Não foi possível agora: \(d)"
        case 503: return "Um parceiro não respondeu. Tente de novo em instantes: o mesmo pedido não é feito duas vezes."
        default: return "A goonersPAY não concluiu o pedido. Tente de novo: o mesmo pedido não é feito duas vezes. (HTTP \(status))"
        }
    }
}
