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
        "crypto_withdrawal_reversed": "Envio de cripto devolvido", "conversion": "Conversão", "fx_credit": "Recebido do exterior",
        "international_payout": "Pagamento no exterior", "international_payout_reversed": "Pagamento no exterior devolvido",
        "investment_buy": "Compra na B3", "investment_settlement": "Liquidação na B3",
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
        case 0: return "Sem conexão com a goonersPAY. Nada foi enviado. Confira a internet e tente de novo."
        case 401: return "A sessão deste aparelho terminou. Nada mudou. Abra o app de novo."
        case 403: return "Este aparelho não pode fazer isso. Peça ao dono da loja."
        case 410: return "A cotação expirou. O preço anterior não vale mais: peça outra."
        default: break
        }
        if d.contains("within the merchant's limit") {
            return "O valor passa do que pode ser antecipado agora. Nada foi cobrado. Use um valor menor ou espere a data das vendas."
        }
        if d.contains("insufficient funds") || d.contains("holds less than") { return "Saldo insuficiente. Nada foi cobrado. Use um valor menor." }
        switch status {
        case 422: return "Algo no pedido não confere: \(d)"
        case 409: return "Não foi possível agora: \(d)"
        case 503: return "Um parceiro não respondeu. Nenhum dinheiro saiu. Tente de novo em instantes."
        default: return "A goonersPAY não concluiu o pedido. Nada foi cobrado. Tente de novo. (HTTP \(status))"
        }
    }
}
