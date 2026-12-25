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

    /// What the merchant owes, and what pays it (docs/02 §6.2): the web console's sentence too.
    public static func owes(_ amount: Int64) -> String {
        "A loja deve \(Money(amount).format()): uma contestação ou um Pix devolvido foi maior que o saldo. As próximas vendas pagam isso primeiro."
    }

    /// What the rolling reserve is for, beside its amount.
    public static let reserve = "Parte de cada antecipação fica guardada para cobrir contestações e volta para o saldo nestas datas:"

    /// Why somebody stops a phone, as the partner's console asks it; the audit trail keeps it.
    public static let stopReasons = ["perdido ou roubado", "quem usava saiu da loja", "trocado por outro"]

    /// What stopping a phone does (docs/02 §8.10), before it is done; the money waits only when it is not the owner who stops it.
    public static func stopPhone(owner: Bool) -> String {
        "Ele para de vender e perde o acesso na hora. As vendas nos outros aparelhos continuam."
            + (owner ? "" : " Por segurança, os saques esperam o dono confirmar no celular dele, por até um dia.")
    }
    public static func phoneStopped(_ name: String, owner: Bool) -> String {
        "\(name) parou." + (owner ? " Ele saiu da lista de aparelhos da loja." : " Avise o dono: os saques esperam a confirmação dele em Aparelhos, por até um dia.")
    }

    /// Over the phones another one stopped, on the owner's: what the answer does.
    public static let ownerAnswers = "Foi você ou alguém da loja? Toque em Confirmar, e os saques voltam. Se o aparelho foi achado, toque em Devolver, e ele volta a vender."

    /// The name a phone of the shop goes by.
    public static func phone(_ d: Device) -> String {
        [d.label, d.model].compactMap { $0?.trimmingCharacters(in: .whitespaces) }.first { !$0.isEmpty } ?? system(d.platform)
    }
    public static func system(_ platform: String?) -> String { platform == "ios" ? "iPhone" : "Android" }

    /// What is known of a phone of the shop: when it last opened the app, or when it stopped and who stopped it.
    public static func phoneLine(_ d: Device, _ shop: [Device], zone: TimeZone = .current) -> String {
        if d.status == "active" { return system(d.platform) + (d.lastSeenAt.map { " · usado em \(moment($0, zone))" } ?? " · ainda não abriu o app") }
        let at = d.revokedAt.map { " em \(moment($0, zone))" } ?? ""
        switch d.revokedBy {
        case "device" where d.revokedByDevice == d.id: return "Saiu da loja" + at
        case "device": return "Parado\(at) por " + (shop.first { $0.id == d.revokedByDevice }.map(phone) ?? "outro aparelho da loja")
        case "root_key": return "Tirado pelo dono" + at
        case "partner", "operator": return "Parado pelo atendimento" + at
        default: return "Parado" + at
        }
    }

    /// What a phone that lost its place in the shop says when it opens (docs/02 §3.2), and the way back.
    public static func removed(at: String?, by: String?, owner: Bool, zone: TimeZone = .current) -> String {
        let day = at.map { " em \(moment($0, zone))" } ?? ""
        let what = switch by {
        case _ where at == nil: "Este aparelho não está na lista da loja."
        case "device": "Outro aparelho da loja parou este\(day)."
        case "root_key": "O dono tirou este aparelho da loja\(day)."
        case "partner", "operator": "O atendimento parou este aparelho\(day)."
        default: "Este aparelho foi parado\(day)."
        }
        return what + (owner ? " Para voltar, digite um código de pareamento, feito em outro aparelho da loja ou pelo atendimento."
            : " Para voltar a vender, peça ao dono para devolvê-lo ou adicioná-lo em Aparelhos.")
    }

    /// The stopped owner's phone, with a code that does not lead back.
    static let otherShop = "Este código é de outra loja. Para usá-lo aqui, primeiro despareie este aparelho."
    static let otherRoot = "A chave da loja mudou, e este aparelho não é mais o do dono. Despareie e pareie de novo com um código."

    /// A copy of the shop's key under a password (docs/03 §4.1).
    public static let keyCopy = "Além do papel, guarde a chave da loja num e-mail, na nuvem ou impressa: a cópia só abre com uma senha sua. Se este celular sumir, ela traz a loja de volta em outro."
    public static let keyCopyPassword = "Escolha uma senha que você não usa em outro lugar. Quatro palavras soltas são fáceis de lembrar e difíceis de adivinhar. Sem a senha a cópia não abre, e ninguém consegue recuperá-la."
    public static let keyCopyMade = "Cópia pronta. Guarde o código ou imprima a folha, e deixe a senha em outro lugar."
    static let weakPassword = "Esta senha é fácil de adivinhar. Use pelo menos \(KeyCopy.shortest) letras, que não sejam só números nem poucas letras repetidas."
    static let passwordsDiffer = "As duas senhas não são iguais. Digite as duas de novo."
    static let wrongPassword = "Esta senha não abre a cópia. Confira letras maiúsculas, acentos e espaços."
    static let brokenCopy = "O código da cópia está incompleto ou tem letras trocadas. Copie-o inteiro: ele começa com ncryptsec1."
    public static let typeRoot = "É a chave que você anotou no papel ao parear o primeiro celular, e começa com nsec1, ou a cópia com senha, que começa com ncryptsec1. Este aparelho passa a ser o do dono."
    /// What goes with the copy, so that whoever finds it in some years knows what it is; the code comes last, to be pasted with all of it.
    public static func keyCopy(shop: String, copy: String) -> String {
        "Cópia da chave da loja \(shop)".trimmingCharacters(in: .whitespaces) + ", do app goonersPAY. Só abre com a senha escolhida ao fazê-la. "
            + "Para usar em outro celular: pareie com um código, toque em \"Sou o dono e perdi o outro celular\" e cole este texto.\n\n\(copy)"
    }
    /// Under the copy's code, on paper.
    public static let keyCopyPaper = ["Só abre com a senha escolhida ao fazê-la.", "No celular novo: Sou o dono e perdi o outro celular."]

    /// Two different journals carry this phone's signature (docs/03 §7.1).
    public static let forked = "O diário deste aparelho foi duplicado. Por segurança, ele não vende no cartão nem envia dinheiro. Despareie e pareie de novo, ou use outro aparelho da loja."

    /// Unpaired without telling the platform.
    public static let leftUntold = "As chaves foram apagadas. A goonersPAY não respondeu, e este aparelho ainda aparece em Aparelhos: pare-o por lá, em outro celular da loja."

    /// Somebody has to confirm it on the phone, and the platform saw nobody do it: a clock that is wrong does that.
    private static let notConfirmed = "A goonersPAY não reconheceu a confirmação deste aparelho. Nada foi feito. Confira a data e a hora do celular e tente de novo."

    /// The key Apple attested is gone from this iPhone, so the platform takes none of its logins (docs/05 §3.6).
    /// The owner's comes back with a code and attests a new one; another one is stopped and added again.
    public static func attestationLost(owner: Bool) -> String {
        attestationLost + (owner ? " Para voltar, digite um código de pareamento, feito em outro aparelho da loja ou pelo atendimento."
            : " Peça ao dono para parar este aparelho em Aparelhos e adicioná-lo de novo.")
    }
    static let attestationLost = "Este iPhone perdeu a chave que prova que o app é o original. Suas vendas e seu dinheiro estão guardados."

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

    /// The method sheet, when the shop has other phones that can take the card (docs/05 §2.11).
    public static let cardOn = "Passar o cartão em"
    public static let thisPhone = "Este aparelho"

    /// On the sheet of a phone whose own cards are off.
    public static let cardsOffHere = "O cartão está desligado nesta versão do app, por segurança. Outro aparelho da loja pode receber. Atualize este app para voltar a aceitar cartão aqui."

    /// Under the name of the phone that takes the card, how it goes there.
    public static func handed(_ a: Answer) -> String {
        switch a.state {
        case nil:
            if a.apart { return "Este aparelho não alcança os outros agora. O app continua tentando. Se preferir, digite a venda direto no outro aparelho." }
            return a.silent ? "Ainda sem resposta. Abra a goonersPAY nesse aparelho, com a tela ligada. O app continua chamando." : "Chamando…"
        case .shown: return a.silent ? unheard : "A cobrança está na tela desse aparelho. Toque em Cobrar lá."
        case .charging:
            if a.silent { return unheard }
            return a.goesOnAs != nil ? "O banco pediu a senha. O cliente aproxima o cartão de novo nesse aparelho e digita a senha." : "Aproxime o cartão nesse aparelho."
        case .authorizing: return "O cartão já foi lido. Falta a resposta do banco."
        default: return "Conferindo com a goonersPAY…"
        }
    }

    private static let unheard = "Sem notícias desse aparelho agora. A cobrança pode continuar lá, e o resultado aparece aqui."

    /// Why another phone did not take the card.
    public static func notTaken(_ phone: String, _ said: ChargeMessage.State?) -> String {
        switch said {
        case .busy: "\(phone) está no meio de outra venda. Nenhum valor foi cobrado."
        case .unable: "\(phone) não aceita cartão agora. Nenhum valor foi cobrado."
        case .refused: "\(phone) não aceitou a cobrança. Nenhum valor foi cobrado."
        case .ended: "\(phone) não terminou a cobrança. Nenhum valor foi cobrado. Tente de novo ou use Pix."
        default: notSent
        }
    }

    public static let notThisSale = "A cobrança do outro aparelho não confere com esta venda. Veja em Vendas antes de cobrar de novo."

    /// On the phone that is asked: who asks, and what became of it.
    public static func asks(_ from: String) -> String { "\(from) pede uma cobrança" }
    public static func calledOff(_ from: String) -> String { "\(from) cancelou a cobrança. Nenhum valor foi cobrado." }
    public static func tryThere(_ from: String) -> String { "A venda é de \(from). Para tentar de novo, cobre por lá." }
    public static let notThisCharge = "Esta cobrança não confere com a da goonersPAY. Nenhum valor foi cobrado. Peça para cobrar de novo."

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

    /// What stands above the shares, when that takes words: there are none, or this phone orders none.
    public static func shares(_ held: Portfolio, owner: Bool) -> String? {
        if held.available == false { return "A goonersPAY ainda não oferece a B3 na sua loja." }
        if !owner { return "Comprar e vender ações, FIIs, ETFs e BDRs é no celular do dono." }
        return held.positions.isEmpty ? "Sem ações, FIIs, ETFs ou BDRs por enquanto." : nil
    }

    /// The suitability questions (Resolução CVM 30) and their answers, 0 to 2. The console asks the same.
    public static let suitability: [(name: String, words: [String])] = [
        ("horizon", ["Por quanto tempo o dinheiro pode ficar investido?", "Menos de 1 ano", "1 a 3 anos", "Mais de 3 anos"]),
        ("tolerance", ["Quanto de perda você aceita?", "Não aceito perder", "Aceito alguma perda", "Aceito grandes oscilações"]),
        ("experience", ["Experiência com renda variável", "Nenhuma", "Alguma", "Ampla"]),
    ]

    public static let notATicker = "Não encontramos este código. Os da B3 têm quatro letras ou números e a classe, como PETR4, B3SA3 ou BOVA11."
    public static let notAQuantity = "Digite quantas, em número inteiro: de 1 a 1.000.000."
    public static let notUnits = "Digite a quantia com vírgula nos decimais, por exemplo 0,5 ou 1.234,56."
    public static let conservative = "Seu perfil é conservador: ações, FIIs, ETFs e BDRs podem perder valor. Você pode vender o que tem."

    /// What to know about an order before confirming it, or confirming it again.
    public static func standing(_ s: Investments.Standing) -> String? {
        switch s {
        case .priced: nil
        case .renewed: "O preço da tela tinha mais de dois minutos. Este é o novo: confira e confirme."
        case .unanswered: "Ainda não se sabe se a ordem foi feita: a resposta não chegou. O app procura por ela. "
            + "Se confirmar de novo, é a mesma ordem, e ela não é feita duas vezes."
        case .notReceived: "A ordem não chegou à goonersPAY: nada foi comprado nem vendido. Confirme de novo se ainda quiser."
        }
    }

    /// The owner gave up on an order whose answer was lost.
    public static let orderLeft = "A ordem pode ter sido feita. Antes de pedir outra, confira em Ordens."

    /// "hoje às 14:32", "28/12 às 10:00": a moment as the API sends it, by the phone's clock.
    public static func moment(_ iso: String, now: Date, zone: TimeZone) -> String? {
        guard let t = ISO8601DateFormatter().date(from: iso) else { return nil }
        var cal = Calendar(identifier: .gregorian)
        cal.timeZone = zone
        let parts: Set<Calendar.Component> = [.year, .month, .day, .hour, .minute]
        let at = cal.dateComponents(parts, from: t)
        return day(Self.iso(at), today: cal.dateComponents(parts, from: now)) + String(format: " às %02d:%02d", at.hour ?? 0, at.minute ?? 0)
    }

    /// The price an estimate was made at, and when it was the last one.
    public static func lastPrice(_ q: InstrumentQuote, now: Date = Date(), zone: TimeZone = .current) -> String {
        sharePrice(q.last) + (moment(q.at, now: now, zone: zone).map { " (\($0))" } ?? "")
    }

    /// "38.5" as "R$ 38,50", and a price with more decimals with up to four of them.
    public static func sharePrice(_ last: String) -> String {
        let parts = last.split(separator: ".", maxSplits: 1, omittingEmptySubsequences: false)
        var places = parts.count > 1 ? String(parts[1].prefix(4)) : ""
        while places.hasSuffix("0") { places.removeLast() }
        while places.count < 2 { places += "0" }
        guard let centavos = Int64(parts[0] + places.prefix(2)) else { return last }
        return Money(centavos).format() + places.dropFirst(2)
    }

    /// What an order moves, before anybody commits to it.
    public static func orderCost(_ e: OrderEstimate, today: DateComponents) -> String {
        e.side == "buy" ? "Sai da conta: cerca de \(Money(e.total).format())"
            : "Entra na conta: cerca de \(Money(e.total).format()), \(on(e.settlesOn, today))"
    }

    /// What to know before ordering: when B3 opens, or that the price is not a promise.
    public static func orderTerms(_ q: InstrumentQuote, _ e: OrderEstimate, now: Date = Date(), zone: TimeZone = .current) -> String {
        if !q.marketOpen { return "A B3 está fechada. " + opens(q.opensAt, now, zone) }
        let price = "A ordem é feita pelo preço do momento."
        guard e.side == "buy" else { return price }
        return price + " Até a corretora responder, \(Money(e.setAside ?? e.total).format()) ficam reservados, e a diferença volta."
    }

    private static func opens(_ at: String?, _ now: Date, _ zone: TimeZone) -> String {
        guard let m = at.flatMap({ moment($0, now: now, zone: zone) }) else { return "Tente no próximo pregão." }
        return "Ela abre \(m.first!.isNumber ? "em \(m)" : m)."
    }

    /// "amanhã", or "em 28/12".
    private static func on(_ iso: String, _ today: DateComponents) -> String {
        let d = day(iso, today: today)
        return d.first?.isNumber == true ? "em \(d)" : d
    }

    /// An order at B3, in a line (docs/09 §5).
    public static func order(_ o: InvestmentOrder, today: DateComponents) -> String {
        let now = switch o.status {
        case "processing": "em processamento"
        case "failed": "não executada"
        case "settled": "liquidada"
        default: "liquida \(day(o.settlesOn ?? "", today: today))"
        }
        return "\(o.side == "buy" ? "Compra" : "Venda") de \(o.quantity) \(o.ticker): \(now)" + (o.partial == true ? " (só uma parte)" : "")
    }

    /// What became of an order at B3, to the person who placed it.
    public static func orderDone(_ o: InvestmentOrder, today: DateComponents) -> String {
        let buy = o.side == "buy", total = Money(o.total).format()
        switch o.status {
        case "processing":
            return "Em processamento: a resposta da corretora ainda não chegou. " + (buy ? "O valor fica reservado" : "As ações ficam reservadas")
                + ", e o app avisa aqui. Não peça de novo."
        case "failed":
            let why = switch o.failureReason {
            case "refused": "A corretora não aceitou o pedido. "
            case "not_received": "O pedido não chegou à corretora. "
            case "canceled": "A operação da goonersPAY encerrou o pedido. "
            default: ""
            }
            return (buy ? "A compra não foi feita. " : "A venda não foi feita. ") + why + (buy ? "O valor voltou para o saldo." : "As ações continuam na carteira.")
        default:
            let done = buy ? "Comprado: \(o.quantity) \(o.ticker) por \(total)."
                : "Vendido: \(o.quantity) \(o.ticker). O dinheiro, \(total), \(o.status == "settled" ? "já está na conta" : "entra na conta \(on(o.settlesOn ?? "", today))")."
            return done + (o.partial == true ? " Só esta parte foi negociada; o resto \(buy ? "voltou para o saldo" : "continua na carteira")." : "")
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

    private static let weekly = ["toda segunda-feira", "toda terça-feira", "toda quarta-feira", "toda quinta-feira", "toda sexta-feira", "todo sábado", "todo domingo"]

    /// What a standing payout does (docs/02 §7.3), in the sentence the platform writes to the merchant too.
    public static func standing(_ t: PayoutTerms) -> String {
        let on = switch t.frequency {
        case "weekly": weekly[(t.weekday ?? 1) - 1]
        case "monthly": "todo mês, no dia \(t.day ?? 0)\((t.day ?? 0) > 28 ? " (ou no último dia do mês)" : ""),"
        default: "todo dia"
        }
        let key = t.destination.key
        let to = switch t.destination.keyType {
        case "cnpj": key.replacingOccurrences(of: "^(..)(...)(...)(....)(..)$", with: "CNPJ $1.$2.$3/$4-$5", options: .regularExpression)
        case "cpf": key.replacingOccurrences(of: "^(...)(...)(...)(..)$", with: "CPF $1.$2.$3-$4", options: .regularExpression)
        case "phone": "do telefone \(key)"
        default: key
        }
        return "\(on) às \(t.time), \(t.keep > 0 ? "o que passar de \(Money(t.keep).format())" : "todo o saldo disponível") vai para a chave Pix \(to)"
            + (t.minimum > PayoutTerms.least ? ", se der pelo menos \(Money(t.minimum).format())" : "")
    }

    private static let skipped: [String: String] = [
        "below_minimum": "o saldo não dava para um saque",
        "payouts_frozen": "as saídas de dinheiro da loja estavam paradas",
        "merchant_not_active": "a loja estava com restrições",
    ]

    /// What became of a standing payout's last date.
    public static func standingRun(_ r: PayoutRun, zone: TimeZone = .current) -> String {
        if r.result == "skipped" { return "Em \(moment(r.at, zone)), nada saiu: \(skipped[r.reason ?? ""] ?? r.reason ?? "")." }
        let what = switch r.result {
        case "paid": "caiu na conta."
        case "processing": "saiu, e falta a resposta do banco."
        default: "não foi feito, e o valor voltou para o saldo."
        }
        return "Em \(moment(r.at, zone)), o saque de \(Money(r.amount ?? 0).format()) " + what
    }

    private static let ended: [String: String] = [
        "device_revoked": "o celular que o programou não fala mais pela loja. Programe de novo, se ainda quiser.",
        "destination_refused": "o banco não aceitou os últimos três. Confira a chave Pix e programe de novo.",
        "merchant_closed": "a loja foi encerrada.",
    ]

    /// Why a standing payout ended, when nobody asked for it; nil when somebody did, or it goes on.
    public static func standingEnd(_ p: PayoutSchedule?) -> String? { ended[p?.endedReason ?? ""].map { "O saque programado parou: \($0)" } }

    public static func standingNext(_ p: PayoutSchedule, zone: TimeZone = .current) -> String { "Próximo: \(moment(p.nextPayoutAt ?? "", zone))." }

    /// What a standing payout is, before there is one; and what is asked before it is set up or stopped.
    public static let standingIntro = "No dia e na hora escolhidos, o que estiver disponível sai sozinho por Pix. Nada é antecipado, então não há tarifa."
    public static let standingLasts = "Vale até alguém parar ou trocar."
    public static let standingStop = "Parar o saque programado? O dinheiro fica no saldo."

    // MARK: past sales and statements, kept on the phone (docs/03 §7.2)

    public static let recordsAbout = "As vendas e os extratos dos últimos \(Records.span) dias ficam guardados neste celular e abrem também sem internet."

    /// "12 vendas · R$ 1.234,56".
    public static func sold(_ count: Int, _ gross: Money) -> String { (count == 1 ? "1 venda" : "\(count) vendas") + " · " + gross.format() }

    /// From when a day's sales are, when the platform was not asked just now.
    public static func kept(_ d: RecordedDay?, now: Date = Date(), zone: TimeZone = .current) -> String {
        guard let d, d.asked > 0 else { return "Sem conexão. Aqui aparecem só as vendas feitas neste celular." }
        let at = ISO8601DateFormatter().string(from: Date(timeIntervalSince1970: TimeInterval(d.asked)))
        return "Guardado neste celular \(moment(at, now: now, zone: zone) ?? at)." + (d.whole ? "" : " O que veio depois pode faltar.")
    }

    /// "Crédito · Visa •••• 1111 · 3×": how a sale was paid.
    public static func paidBy(_ p: PaymentIntent) -> String {
        let c = p.latestAttempt?.card, brand = c?.brand ?? ""
        let card = c?.last4.flatMap { $0.isEmpty ? nil : "\(brand.prefix(1).uppercased() + brand.dropFirst()) •••• \($0)" }
        return [Today.method(p.method), card, p.installments.flatMap { $0.count > 1 ? "\($0.count)×" : nil }].compactMap { $0 }.joined(separator: " · ")
    }

    /// Under a day's sales: the cash is in this phone's journal, and nowhere in the list.
    public static func cashApart(_ count: Int, _ gross: Money) -> String {
        count == 0 ? "As vendas em dinheiro não entram nesta lista." : "Em dinheiro, neste celular: \(sold(count, gross)), fora desta lista."
    }

    /// Statements that did not pass their checks on this phone; `days` as the API writes them.
    public static func failedStatements(_ days: [String], today: DateComponents) -> String {
        days.count == 1 ? "O extrato de \(day(days[0], today: today)) não conferiu. Não use esse extrato e fale com o suporte."
            : "\(days.count) extratos não conferiram: \(days.map { day($0, today: today) }.joined(separator: ", ")). Não use esses extratos e fale com o suporte."
    }

    /// Sales of this phone that a statement should have had by now.
    public static func unlisted(_ sales: [OwnSale], today: DateComponents) -> String {
        let total = Money(sales.reduce(0) { $0 + $1.centavos }).format()
        let first = day(Records.day(sales.map(\.at).min() ?? 0), today: today)
        return (sales.count == 1 ? "1 venda feita neste celular falta nos extratos, ou está lá com outro valor: \(total), \(first)."
            : "\(sales.count) vendas feitas neste celular faltam nos extratos, ou estão lá com outro valor: \(total) no total, a primeira \(first).") + " Fale com o suporte."
    }

    /// Beside one of those.
    public static let unlisted = "Falta no extrato, ou está lá com outro valor. Fale com o suporte."

    // MARK: payment links and what the shop shows of itself (docs/05 §2.10), in the web console's words

    private static let links = ["open": "Aberto", "paid": "Pago", "expired": "Venceu", "closed": "Encerrado"]

    /// How a link stands. What one customer owes is waited for.
    public static func link(_ l: PaymentLink) -> String { l.open && l.singleUse ? "Aguardando" : links[l.status] ?? l.status }

    /// What came in through a link that anybody may pay; nil for one that is paid once.
    public static func linkPaid(_ l: PaymentLink) -> String? {
        if l.singleUse { return nil }
        if l.payments.count == 0 { return "Nenhum pagamento ainda" }
        return "\(l.payments.count) \(l.payments.count == 1 ? "pagamento" : "pagamentos"), \(Money(l.payments.amount).format())"
    }

    /// What the shop writes to a customer with a link: the address comes last, so that every messenger finds it.
    public static func linkMessage(_ shop: String, _ l: PaymentLink) -> String { "\(shop): \(l.title), \(Money(l.amount).format()). Pague com Pix em \(l.url)" }

    public static let linkAbout = "O cliente abre o endereço em qualquer celular, vê a loja e o valor, e paga com Pix. O preço não muda depois: para outro preço, faça outro link."
    public static let linkScan = "Aponte a câmera do celular e pague com Pix."
    public static let linkSecret = "Mande só a quem vai pagar: o link vale uma vez, e o endereço não dá para adivinhar."
    public static func linkUntil(_ l: PaymentLink, zone: TimeZone = .current) -> String? { l.open ? l.expiresAt.map { "Vale até \(moment($0, zone))." } : nil }
    public static func closeLink(_ l: PaymentLink) -> String {
        l.singleUse ? "Encerrar este link? O cliente não consegue mais pagar por ele."
            : "Encerrar este link? Ninguém mais começa a pagar por ele. Um link encerrado não volta."
    }
    public static let linkClosed = "O endereço continua no ar e diz ao cliente que não recebe mais."
    public static let noTitle = "Falta dizer o que está sendo pago. Nada foi feito. Escreva um título de até 80 letras."

    /// What the shop's public name does, or what gives it one.
    public static func publicName(_ p: PublicProfile) -> String {
        guard let base = p.linksUrl else { return "O primeiro link dá à loja um nome tirado do nome dela. Se preferir, escolha antes." }
        return "Os endereços começam com \(base)/. Quem já tem um endereço continua pagando por ele se o nome mudar."
    }
    public static let nameChanged = "Os links novos já saem com ele. Uma loja pode ter até cinco nomes, e nenhum passa para outra."

    /// What the owner's signature under the shop's profile does.
    public static let profileAbout = "Clientes que usam Nostr encontram a loja por este endereço e conferem que ele é dela. O perfil é público, assinado com a chave raiz."
    public static let profileOut = "O perfil público da loja está no ar no Nostr, assinado pelo dono."
    public static let profileOld = "O perfil público da loja no Nostr ainda diz o que valia antes. Confira o novo e assine de novo."
    public static let profileWithdraw = "Tirar o perfil do ar? A goonersPAY deixa de confirmar o endereço da loja no Nostr. O nome e os links continuam."
    public static let profileUnknown = "Esta versão do app não conhece o perfil que a goonersPAY propõe. Nada foi assinado. Atualize o app."

    /// What the shop's profile will say, line by line, before the owner signs it.
    public static func profile(_ p: ProfileContent) -> [(what: String, says: String)] {
        let lines: [(what: String, says: String)] = [
            ("Nome", p.displayName),
            ("Endereço no Nostr", p.nip05),
            ("CNPJ", p.cnpj ?? ""),
            ("Cidade", p.city),
            ("Recebe por", p.methods.map { methods[$0] ?? $0 }.joined(separator: ", ")),
            ("Recibos assinados por", p.receipts.signer),
            ("Relays", p.receipts.relays.joined(separator: ", ")),
        ]
        return lines.filter { !$0.says.isEmpty }
    }
    private static let methods = ["card_present": "cartão", "card": "cartão pela internet", "pix": "Pix", "payment_link": "link de pagamento"]

    /// The day so many days from now, in Brasília, as YYYY-MM-DD.
    static func dayAfter(_ days: Int, _ now: Date) -> String {
        var cal = Calendar(identifier: .gregorian)
        cal.timeZone = brasilia
        return iso(cal.dateComponents([.year, .month, .day], from: cal.date(byAdding: .day, value: days, to: now) ?? now))
    }

    public static let notReais = "Digite o valor em reais, por exemplo 150,00."
    public static let notADay = "Digite o dia do mês, de 1 a 31."
    public static let noKey = "Digite a chave Pix."

    /// Money waits: another phone of the shop was stopped (docs/02 §8.10), or the merchant's root key changed or is being replaced (docs/03 §4.4).
    private static func frozen(_ detail: String, _ zone: TimeZone) -> String {
        guard let r = detail.range(of: #"until \d\S+Z"#, options: .regularExpression) else {
            return "Os saques estão parados enquanto a chave da loja é trocada. As vendas continuam. Fale com o suporte."
        }
        let until = moment(String(detail[r].dropFirst(6)), zone)
        return detail.contains("another one was stopped")
            ? "Um aparelho da loja foi parado por outro, e os saques esperam o dono confirmar em Aparelhos, no celular dele. Sem resposta, voltam em \(until). As vendas continuam."
            : "Os saques voltam em \(until). A chave da loja foi trocada, e o dinheiro espera um dia por segurança. As vendas continuam."
    }

    /// A moment of the platform's, on this phone's clock: "24/12 às 14:32".
    private static func moment(_ at: String, _ zone: TimeZone) -> String {
        guard let date = ISO8601DateFormatter().date(from: at) else { return at }
        let f = DateFormatter()
        f.locale = Locale(identifier: "pt_BR")
        f.timeZone = zone
        f.dateFormat = "dd/MM 'às' HH:mm"
        return f.string(from: date)
    }

    private static let linkWasPaid = "O cliente já tinha pago. O link já acabou, e a venda está em Dinheiro."

    /// An API failure as a calm sentence.
    public static func calm(status: Int, detail: String?, zone: TimeZone = .current, code: String? = nil, now: Date = Date()) -> String {
        let d = detail ?? ""
        switch code {
        case "market_closed":
            let at = d.range(of: " at ", options: .backwards).map { String(d[$0.upperBound...]) }
            return "A B3 está fechada. Nada foi pedido. " + opens(at, now, zone)
        case "unlisted_instrument": return notATicker
        case "investor_profile_missing": return "Falta o perfil de investidor. Nada foi pedido. O dono responde três perguntas em Ativos."
        case "investor_profile_unsuitable": return conservative + " Se isso mudou, responda as perguntas de novo."
        case "not_configured": return "A goonersPAY ainda não oferece isto na sua loja. Nada foi feito."
        case "step_up_required": return notConfirmed
        case "device_in_doubt": return forked
        case "merchant_not_active": return "A loja não pode receber nem sacar agora. Nada foi feito. Fale com o suporte."
        case "already_paid": return linkWasPaid
        default: break
        }
        if status == 409, d.hasSuffix(" was already paid") { return linkWasPaid }
        if d.contains("too many links with this title") { return "Já há muitos links com este título. Nada foi feito. Escreva outro." }
        if status == 409, d.hasSuffix(" is taken") { return "Este nome já é de outra loja. Nada mudou. Escolha outro." }
        if status == 409, d.hasSuffix(" was withdrawn") { return "Este nome não pode mais ser usado. Nada mudou. A operação da goonersPAY o retirou; escolha outro." }
        if d.contains("a shop has at most") { return "Esta loja já teve cinco nomes. Nada mudou. Ela pode voltar a um que já foi dela." }
        if status == 409, d.contains("already revoked") { return "Este aparelho já estava parado." }
        if status == 409, d.contains("payout has already ended") { return "Este saque programado já tinha parado." }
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
        if d.contains(" held, ") { return "Você não tem tantas na carteira. Nada foi vendido." }
        if status == 409, d.contains("request a new quote") { return "Esta cotação não vale mais. Nada saiu. O saldo mudou desde então: peça outra." }
        if let at = d.range(of: " owes ") { return "Nada saiu. " + owes(Int64(d[at.upperBound...].prefix { $0.isNumber }) ?? 0) }
        if d.contains("insufficient funds") || d.contains("holds less than") { return "Saldo insuficiente. Nada foi cobrado. Use um valor menor." }
        if let r = d.range(of: " trades at least ") {
            let least = d[r.upperBound...].replacingOccurrences(of: " and ", with: " e ").replacingOccurrences(of: #"(\d)\.(\d)"#, with: "$1,$2", options: .regularExpression)
            return "Quantia pequena demais. Nada foi cobrado. O mínimo na corretora é \(least)."
        }
        if d.contains("already used") { return "Este pedido já foi feito. Confira o extrato em Dinheiro antes de repetir." }
        if d.contains("still in progress") { return "Este pedido ainda está em andamento. Espere um instante e confira." }
        switch status {
        case 422 where d.contains("destination.key "): return "A chave Pix não confere com o tipo escolhido. Nada saiu. Confira o tipo e a chave."
        case 422 where d.contains(": title says what"): return noTitle
        case 422 where d.contains(" above the limit of "):
            let most = d.range(of: " limit of ").flatMap { Int64(d[$0.upperBound...].prefix { $0.isNumber }) } ?? 0
            return "Valor alto demais. Nada foi feito. O máximo por pagamento é \(Money(most).format())."
        case 422 where d.contains(": name has "): return "Este nome não serve. Nada mudou. Use de 3 a 30 letras minúsculas sem acento, números e hífens."
        case 422 where d.contains(" is kept free,"): return "Este nome é reservado. Nada mudou. Um cliente o tomaria por outra empresa; escolha outro."
        case 422 where d.contains(": event: "):
            return "A goonersPAY não aceitou a assinatura. Nada foi publicado. Confira a data e a hora do celular, atualize o app e tente de novo."
        case 422: return "Algo no pedido não confere: \(d)"
        case 409: return "Não foi possível agora: \(d)"
        case 503: return "Um parceiro não respondeu. Tente de novo em instantes: o mesmo pedido não é feito duas vezes."
        default: return "A goonersPAY não concluiu o pedido. Tente de novo: o mesmo pedido não é feito duas vezes. (HTTP \(status))"
        }
    }
}
