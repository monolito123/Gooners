package br.com.gooners.pay.core.wording

import br.com.gooners.pay.core.Money
import br.com.gooners.pay.core.api.CashTotal
import br.com.gooners.pay.core.api.Conversion
import br.com.gooners.pay.core.api.Device
import br.com.gooners.pay.core.api.InstrumentQuote
import br.com.gooners.pay.core.api.InvestmentOrder
import br.com.gooners.pay.core.api.OrderEstimate
import br.com.gooners.pay.core.api.PaymentIntent
import br.com.gooners.pay.core.api.PaymentLink
import br.com.gooners.pay.core.api.Payout
import br.com.gooners.pay.core.api.PayoutRun
import br.com.gooners.pay.core.api.PayoutSchedule
import br.com.gooners.pay.core.api.PayoutTerms
import br.com.gooners.pay.core.api.Portfolio
import br.com.gooners.pay.core.api.ProfileContent
import br.com.gooners.pay.core.api.PublicProfile
import br.com.gooners.pay.core.auth.KeyCopy
import br.com.gooners.pay.core.invest.Investments
import br.com.gooners.pay.core.records.OwnSale
import br.com.gooners.pay.core.records.RecordedDay
import br.com.gooners.pay.core.records.Records
import br.com.gooners.pay.core.remote.Answer
import br.com.gooners.pay.core.remote.ChargeMessage.State
import br.com.gooners.pay.core.today.Today
import java.time.Instant
import java.time.LocalDate
import java.time.ZoneId
import java.time.format.DateTimeFormatter

/**
 * The words the apps use for money (docs/06 §6): time instead of jargon, the ledger in the
 * merchant's terms, and errors that say what happened, what it means for the money and what
 * to do next. The iOS kit has the same table (Wording.swift); the tests hold both to it.
 */
object Wording {
    private val dayMonth = DateTimeFormatter.ofPattern("dd/MM")
    private val full = DateTimeFormatter.ofPattern("dd/MM/yyyy")
    private val hour = DateTimeFormatter.ofPattern("HH:mm")

    /** "hoje", "amanhã", "ontem", "28/11", or "28/11/2027" outside this year. */
    fun day(date: LocalDate, today: LocalDate): String = when (date) {
        today -> "hoje"
        today.plusDays(1) -> "amanhã"
        today.minusDays(1) -> "ontem"
        else -> if (date.year == today.year) date.format(dayMonth) else date.format(full)
    }

    /** "2026-11-28", as the API sends it. */
    fun day(iso: String, today: LocalDate): String = runCatching { day(LocalDate.parse(iso.take(10)), today) }.getOrDefault(iso)

    private val entries = mapOf(
        "card_capture" to "Venda no cartão", "card_capture_reversal" to "Venda no cartão desfeita", "pix_received" to "Pix recebido",
        "refund" to "Estorno", "refund_returned" to "Estorno devolvido", "pix_refund_send" to "Estorno por Pix", "pix_refund_confirm" to "Estorno por Pix confirmado",
        "pix_refund_returned" to "Estorno por Pix devolvido", "pix_med_return" to "Devolução Pix (MED)", "chargeback" to "Contestação",
        "chargeback_won" to "Contestação ganha", "payout_send" to "Saque por Pix", "payout_confirm" to "Saque confirmado",
        "payout_returned" to "Saque devolvido", "scheme_settlement" to "Liquidação da bandeira", "crypto_settle" to "Pagamento em cripto",
        "crypto_deposit" to "Depósito em cripto", "crypto_sale" to "Venda de cripto", "crypto_withdrawal" to "Envio de cripto",
        "crypto_withdrawal_reversed" to "Envio de cripto devolvido", "conversion" to "Conversão", "conversion_reversed" to "Devolução de conversão", "fx_credit" to "Recebido do exterior",
        "international_payout" to "Pagamento no exterior", "international_payout_reversed" to "Pagamento no exterior devolvido",
        "investment_buy" to "Compra na B3", "investment_reversed" to "Devolução de compra na B3", "investment_settlement" to "Liquidação na B3",
        "instant_release" to "Venda liberada na hora", "scheduled_release" to "Venda liberada na data", "transfer" to "Transferência",
        "reserve_release" to "Reserva de garantia devolvida", "shortfall_recovery" to "Valor em aberto quitado",
        "suspense_allocation" to "Acerto de conciliação",
    )

    /** A ledger entry's type in the merchant's words; an unknown type reads as its code. */
    fun entry(type: String): String = entries[type] ?: type.replace('_', ' ')

    private val adjustments = mapOf(
        "refund" to "Estorno", "reversal" to "Venda cancelada", "med_return" to "Devolução Pix (MED)", "chargeback" to "Contestação",
        "chargeback_reversed" to "Contestação ganha",
    )

    /** What a daily statement calls money of a sale that went back, or came back (docs/03 §6.2). */
    fun adjustment(type: String): String = adjustments[type] ?: type.replace('_', ' ')

    /** Why an approved sale pays less, or later, than usual (docs/07 §1.4); null when it does not. */
    fun saleNote(reserve: Long, limited: Boolean): String? = when {
        limited -> "Seu limite de antecipação está em uso. O valor entra na data normal, sem tarifa de antecipação."
        reserve > 0 -> "Mais ${Money(reserve).format()} na reserva de garantia. Em Dinheiro você vê quando ela volta."
        else -> null
    }

    /** What the merchant owes, and what pays it (docs/02 §6.2): the web console's sentence too. */
    fun owes(amount: Long) = "A loja deve ${Money(amount).format()}: uma contestação ou um Pix devolvido foi maior que o saldo. As próximas vendas pagam isso primeiro."

    /** What the rolling reserve is for, beside its amount. */
    const val RESERVE = "Parte de cada antecipação fica guardada para cobrir contestações e volta para o saldo nestas datas:"

    /** Why somebody stops a phone, as the partner's console asks it; the audit trail keeps it. */
    val STOP_REASONS = listOf("perdido ou roubado", "quem usava saiu da loja", "trocado por outro")

    /** What stopping a phone does (docs/02 §8.10), before it is done; the money waits only when it is not the owner who stops it. */
    fun stopPhone(owner: Boolean): String = "Ele para de vender e perde o acesso na hora. As vendas nos outros aparelhos continuam." +
        if (owner) "" else " Por segurança, os saques esperam o dono confirmar no celular dele, por até um dia."
    fun phoneStopped(name: String, owner: Boolean): String = "$name parou." +
        if (owner) " Ele saiu da lista de aparelhos da loja." else " Avise o dono: os saques esperam a confirmação dele em Aparelhos, por até um dia."

    /** Over the phones another one stopped, on the owner's: what the answer does. */
    const val OWNER_ANSWERS = "Foi você ou alguém da loja? Toque em Confirmar, e os saques voltam. Se o aparelho foi achado, toque em Devolver, e ele volta a vender."

    /** The name a phone of the shop goes by. */
    fun phone(d: Device): String = listOf(d.label, d.model).firstOrNull { !it.isNullOrBlank() } ?: system(d.platform)
    fun system(platform: String): String = if (platform == "ios") "iPhone" else "Android"

    /** What is known of a phone of the shop: when it last opened the app, or when it stopped and who stopped it. */
    fun phoneLine(d: Device, shop: List<Device>, zone: ZoneId = ZoneId.systemDefault()): String {
        if (d.status == "active") return system(d.platform) + (d.lastSeenAt?.let { " · usado em ${moment(it, zone)}" } ?: " · ainda não abriu o app")
        val at = d.revokedAt?.let { " em ${moment(it, zone)}" }.orEmpty()
        return when (d.revokedBy) {
            "device" -> if (d.revokedByDevice == d.id) "Saiu da loja$at" else "Parado$at por " + (shop.find { it.id == d.revokedByDevice }?.let(::phone) ?: "outro aparelho da loja")
            "root_key" -> "Tirado pelo dono$at"
            "partner", "operator" -> "Parado pelo atendimento$at"
            else -> "Parado$at"
        }
    }

    /** What a phone that lost its place in the shop says when it opens (docs/02 §3.2), and the way back. */
    fun removed(at: String?, by: String?, owner: Boolean, zone: ZoneId = ZoneId.systemDefault()): String {
        val moment = at?.let { " em ${moment(it, zone)}" }.orEmpty()
        val what = when {
            at == null -> "Este aparelho não está na lista da loja."
            by == "device" -> "Outro aparelho da loja parou este$moment."
            by == "root_key" -> "O dono tirou este aparelho da loja$moment."
            by == "partner" || by == "operator" -> "O atendimento parou este aparelho$moment."
            else -> "Este aparelho foi parado$moment."
        }
        return "$what " + if (owner) "Para voltar, digite um código de pareamento, feito em outro aparelho da loja ou pelo atendimento."
            else "Para voltar a vender, peça ao dono para devolvê-lo ou adicioná-lo em Aparelhos."
    }

    /** The stopped owner's phone, with a code that does not lead back. */
    const val OTHER_SHOP = "Este código é de outra loja. Para usá-lo aqui, primeiro despareie este aparelho."
    const val OTHER_ROOT = "A chave da loja mudou, e este aparelho não é mais o do dono. Despareie e pareie de novo com um código."

    /** A copy of the shop's key under a password (docs/03 §4.1). */
    const val KEY_COPY = "Além do papel, guarde a chave da loja num e-mail, na nuvem ou impressa: a cópia só abre com uma senha sua. Se este celular sumir, ela traz a loja de volta em outro."
    const val KEY_COPY_PASSWORD = "Escolha uma senha que você não usa em outro lugar. Quatro palavras soltas são fáceis de lembrar e difíceis de adivinhar. Sem a senha a cópia não abre, e ninguém consegue recuperá-la."
    const val KEY_COPY_MADE = "Cópia pronta. Guarde o código ou imprima a folha, e deixe a senha em outro lugar."
    const val WEAK_PASSWORD = "Esta senha é fácil de adivinhar. Use pelo menos ${KeyCopy.SHORTEST} letras, que não sejam só números nem poucas letras repetidas."
    const val PASSWORDS_DIFFER = "As duas senhas não são iguais. Digite as duas de novo."
    const val WRONG_PASSWORD = "Esta senha não abre a cópia. Confira letras maiúsculas, acentos e espaços."
    const val BROKEN_COPY = "O código da cópia está incompleto ou tem letras trocadas. Copie-o inteiro: ele começa com ncryptsec1."
    const val TYPE_ROOT = "É a chave que você anotou no papel ao parear o primeiro celular, e começa com nsec1, ou a cópia com senha, que começa com ncryptsec1. Este aparelho passa a ser o do dono."
    /** What goes with the copy, so that whoever finds it in some years knows what it is; the code comes last, to be pasted with all of it. */
    fun keyCopy(shop: String, copy: String): String = "Cópia da chave da loja $shop".trim() + ", do app goonersPAY. Só abre com a senha escolhida ao fazê-la. " +
        "Para usar em outro celular: pareie com um código, toque em \"Sou o dono e perdi o outro celular\" e cole este texto.\n\n$copy"
    /** Under the copy's code, on paper. */
    val KEY_COPY_PAPER = listOf("Só abre com a senha escolhida ao fazê-la.", "No celular novo: Sou o dono e perdi o outro celular.")

    /** Two different journals carry this phone's signature (docs/03 §7.1). */
    const val FORKED = "O diário deste aparelho foi duplicado. Por segurança, ele não vende no cartão nem envia dinheiro. Despareie e pareie de novo, ou use outro aparelho da loja."

    /** Unpaired without telling the platform. */
    const val LEFT_UNTOLD = "As chaves foram apagadas. A goonersPAY não respondeu, e este aparelho ainda aparece em Aparelhos: pare-o por lá, em outro celular da loja."

    /** Somebody has to confirm it on the phone, and the platform saw nobody do it: a clock that is wrong does that. */
    private const val NOT_CONFIRMED = "A goonersPAY não reconheceu a confirmação deste aparelho. Nada foi feito. Confira a data e a hora do celular e tente de novo."

    /** Operations stopped this version of the app, or its card sales (docs/05 §2.4). */
    const val UPDATE = "Esta versão do goonersPAY foi desligada por segurança. Seu dinheiro, suas vendas e as chaves da loja continuam guardados. Atualize o app para voltar a vender."
    const val UPDATE_SALE = "Esta versão do app foi desligada por segurança. Nenhum valor foi cobrado. Atualize o app para continuar vendendo."
    const val CARDS_OFF = "O cartão está desligado nesta versão do app, por segurança. Receba por Pix e atualize o app para voltar a aceitar cartão."
    const val CARDS_OFF_SALE = "O cartão foi desligado nesta versão do app, por segurança. Nenhum valor foi cobrado. Receba por Pix e atualize o app."

    /** A sale whose answer never came (docs/05 §2.3): first a check, then the truth that nobody knows yet. */
    const val CHECKING = "A resposta não chegou. O app está conferindo se a venda passou."
    const val UNANSWERED = "Ainda não se sabe se esta venda passou. Não cobre de novo sem conferir. O app continua tentando e avisa no teclado."
    const val NOT_SENT = "A venda não chegou à goonersPAY. Nenhum valor foi cobrado. Tente de novo."

    /** Under a QR code while there is no connection. */
    const val QR_OFFLINE = "Sem resposta da goonersPAY. O cliente pode pagar mesmo assim; a tela muda quando a conexão voltar."

    /** The phone cannot reach the platform (docs/05 §2.5): what goes on without it, and how to come back. */
    fun offline(pix: Boolean): String = if (pix) "Sem resposta da goonersPAY. O cartão precisa da internet; Pix e dinheiro continuam."
        else "Sem resposta da goonersPAY. Cartão e Pix precisam da internet; dinheiro continua."
    const val BACK_ONLINE = "A goonersPAY voltou a responder. Conecte para vender no cartão e ver seu dinheiro."
    const val STILL_OFFLINE = "Ainda sem resposta da goonersPAY. Confira a internet deste celular."
    const val OFFLINE_SHEET = "O cartão precisa da internet. Para conectar, volte ao teclado."
    const val NO_SESSION = "Sem conexão com a goonersPAY. Toque em Conectar e tente de novo."

    /** Pix by a static code, made on the phone (docs/02 §4.4): on screen, then on the keypad. */
    const val CODE_CHECK = "Este celular não vê o pagamento chegar. Confira no app do banco do cliente, não em foto: Pix feito (agendado não vale), valor certo e hora de agora."
    const val CODE_WATCHED = "A goonersPAY voltou a responder: a tela muda sozinha quando o Pix chegar."
    const val CODE_WAITING = "Pix por código, a confirmar. O app avisa aqui quando ele chegar."
    const val CODE_MISSING = "Este Pix ainda não chegou. O cliente pode ter só agendado o pagamento. O app continua procurando."
    const val CODE_PAID = "O Pix chegou, e a venda está confirmada."
    fun codesWaiting(n: Int, total: Money): String = "$n Pix por código a confirmar, ${total.format()} no total. O app avisa aqui quando chegarem."
    fun codesPaid(n: Int, total: Money): String = "$n Pix por código chegaram, ${total.format()} no total."
    const val CODE_UNPAID = "Este Pix não chegou em um dia. Nenhum valor entrou por este código. Se o cliente mostrou o comprovante, fale com o suporte."
    /** The code for the shop's counter, as in the console. */
    const val COUNTER_CODE = "Imprima e deixe no caixa. O cliente digita o valor no app do banco, e cada Pix vira uma venda, aqui e nos outros celulares. " +
        "Confira o valor antes de entregar: quem paga escolhe quanto."
    fun otherAmount(asked: Money): String = "O cliente pagou um valor diferente do pedido, que era ${asked.format()}."

    /** A sale in cash (docs/03 §7.1). */
    const val CASH_UNDONE = "Venda em dinheiro desfeita. Devolva o valor ao cliente."
    const val CASH_KEPT = "Não deu para desfazer a venda neste celular. Ela continua anotada."
    fun undoCash(amount: Money, time: String): String = "Desfazer a venda de ${amount.format()} em dinheiro, das $time? Ela sai do total do dia."
    const val CASH_NOT_KEPT = "Não deu para anotar a venda neste celular. Tente de novo."

    /** Before the phone is unpaired: what is lost with its keys. unsent: the cash sales only this phone knows of. */
    fun unpair(owner: Boolean, unsent: CashTotal): String = listOfNotNull(
        "As chaves deste aparelho serão apagadas.",
        "Sem a chave raiz anotada, você não poderá autorizar novos aparelhos.".takeIf { owner },
        "Vendas em dinheiro que a goonersPAY ainda não recebeu se perdem: ${Money(unsent.gross).format()}. Para guardá-las, conecte antes.".takeIf { unsent.sales > 0 },
    ).joinToString(" ")

    /** A crypto payment the customer has sent, by the step it is at (Attempt.status, docs/02 §11.1). */
    fun arrivingTitle(step: String?): String = if (step == "selling") "Pagamento recebido" else "Aguardando a rede"
    fun arriving(step: String?): String =
        if (step == "selling") "As moedas chegaram e estão sendo vendidas por reais. A venda entra no saldo assim que terminar."
        else "O pagamento apareceu, e a rede ainda não o confirmou. Entregue o produto só depois da confirmação; em Bitcoin isso pode passar de uma hora."
    const val ARRIVING_OFFLINE = "Sem resposta da goonersPAY. O pagamento continua em andamento; a tela muda quando a conexão voltar."
    const val UNCONFIRMED = "A rede não confirmou o pagamento a tempo. Nenhum valor entrou. Faça outra cobrança."
    const val BLOCKED = "O pagamento não passou na verificação de segurança. Nenhum valor entrou. Fale com o suporte."

    /** What the keypad says of a sale that went on without the cashier; result is its own message, when it has one, step a crypto payment's. */
    fun openSale(card: Boolean, givenUp: Boolean, approved: Boolean, result: String?, step: String? = null): String = when {
        approved && givenUp -> "O cliente pagou depois de você cancelar. Veja a venda para ficar com ela ou devolver o valor."
        approved -> "A venda foi aprovada."
        result != null -> result
        step != null -> arriving(step)
        card -> "Ainda sem resposta. O app continua conferindo se a venda passou."
        else -> "O QR Code continua valendo. O app avisa aqui se o cliente pagar."
    }

    /** Why the platform took no card for a sale. */
    fun saleRefused(code: String?, detail: String?): String = when {
        code == "merchant_not_active" -> "A loja não pode vender agora. Nenhum valor foi cobrado. Fale com o suporte."
        "frozen for a risk review" in detail.orEmpty() -> "Este terminal está parado para uma análise de segurança. Nenhum valor foi cobrado. Receba por Pix e fale com o suporte."
        code == "integrity_refused" || code == "assertion_invalid" -> "Este aparelho não passou na verificação de segurança. Nenhum valor foi cobrado. Receba por Pix e atualize o app pela loja oficial."
        else -> "A goonersPAY não autorizou agora. Nenhum valor foi cobrado. Tente de novo ou use Pix."
    }

    /** The method sheet, when the shop has other phones that can take the card (docs/05 §2.11). */
    const val CARD_ON = "Passar o cartão em"
    const val THIS_PHONE = "Este aparelho"

    /** On the sheet of a phone whose own cards are off. */
    const val CARDS_OFF_HERE = "O cartão está desligado nesta versão do app, por segurança. Outro aparelho da loja pode receber. Atualize este app para voltar a aceitar cartão aqui."

    /** Under the name of the phone that takes the card, how it goes there. */
    fun handed(a: Answer): String = when (a.state) {
        null -> when {
            a.apart -> "Este aparelho não alcança os outros agora. O app continua tentando. Se preferir, digite a venda direto no outro aparelho."
            a.silent -> "Ainda sem resposta. Abra a goonersPAY nesse aparelho, com a tela ligada. O app continua chamando."
            else -> "Chamando…"
        }
        State.SHOWN -> if (a.silent) UNHEARD else "A cobrança está na tela desse aparelho. Toque em Cobrar lá."
        State.CHARGING -> when {
            a.silent -> UNHEARD
            a.goesOnAs != null -> "O banco pediu a senha. O cliente aproxima o cartão de novo nesse aparelho e digita a senha."
            else -> "Aproxime o cartão nesse aparelho."
        }
        State.AUTHORIZING -> "O cartão já foi lido. Falta a resposta do banco."
        else -> "Conferindo com a goonersPAY…"
    }

    private const val UNHEARD = "Sem notícias desse aparelho agora. A cobrança pode continuar lá, e o resultado aparece aqui."

    /** Why another phone did not take the card. */
    fun notTaken(phone: String, said: State?): String = when (said) {
        State.BUSY -> "$phone está no meio de outra venda. Nenhum valor foi cobrado."
        State.UNABLE -> "$phone não aceita cartão agora. Nenhum valor foi cobrado."
        State.REFUSED -> "$phone não aceitou a cobrança. Nenhum valor foi cobrado."
        State.ENDED -> "$phone não terminou a cobrança. Nenhum valor foi cobrado. Tente de novo ou use Pix."
        else -> NOT_SENT
    }

    const val NOT_THIS_SALE = "A cobrança do outro aparelho não confere com esta venda. Veja em Vendas antes de cobrar de novo."

    /** On the phone that is asked: who asks, and what became of it. */
    fun asks(from: String): String = "$from pede uma cobrança"
    fun calledOff(from: String): String = "$from cancelou a cobrança. Nenhum valor foi cobrado."
    fun tryThere(from: String): String = "A venda é de $from. Para tentar de novo, cobre por lá."
    const val NOT_THIS_CHARGE = "Esta cobrança não confere com a da goonersPAY. Nenhum valor foi cobrado. Peça para cobrar de novo."

    /** "Cancelar venda" (docs/06 §5): what became of it. */
    const val CANCELLED = "Venda cancelada. O cliente não será cobrado."
    const val RETURNED_PIX = "Venda cancelada. O valor volta ao cliente por Pix."
    const val RETURNED_CARD = "A venda já era de outro dia, então foi estornada. O valor volta ao cartão do cliente."

    /** Why "Cancelar venda" did not work. status is 0 when no answer came. */
    fun notCancelled(status: Int, code: String?): String = when {
        status == 0 || status >= 500 || status == 429 || code == "idempotency_in_progress" ->
            "Sem resposta da goonersPAY. Ainda não se sabe se a venda foi cancelada. Tente de novo: ela não é desfeita duas vezes."
        code == "app_update_required" -> "Esta versão do app foi desligada por segurança. A venda continua valendo. Atualize o app para cancelar."
        code == "insufficient_funds" -> "O saldo da loja não cobre a devolução. A venda continua valendo. Tente de novo quando entrar dinheiro."
        code == "refund_failed" -> "O banco recusou a devolução. A venda continua valendo. Tente de novo mais tarde ou fale com o suporte."
        else -> "Esta venda não pode ser cancelada pelo app. Ela continua valendo. Fale com o suporte."
    }

    /** What became of a conversion (docs/09 §2.1). */
    fun conversion(x: Conversion): String = when (x.status) {
        "executed" -> (if (x.side == "buy") "Comprado: " else "Vendido: ") + "${x.amount.replace('.', ',')} ${x.asset}." +
            if (x.partial) " Só esta parte foi negociada; o resto voltou para o saldo." else ""
        "processing" -> "Em processamento: a resposta da corretora ainda não chegou. A quantia fica reservada, e o app avisa aqui. Não peça de novo."
        else -> "A conversão não foi feita. A quantia voltou para o saldo."
    }

    /** What stands above the shares, when that takes words: there are none, or this phone orders none. */
    fun shares(held: Portfolio, owner: Boolean): String? = when {
        !held.available -> "A goonersPAY ainda não oferece a B3 na sua loja."
        !owner -> "Comprar e vender ações, FIIs, ETFs e BDRs é no celular do dono."
        else -> "Sem ações, FIIs, ETFs ou BDRs por enquanto.".takeIf { held.positions.isEmpty() }
    }

    /** The suitability questions (Resolução CVM 30) and their answers, 0 to 2. The console asks the same. */
    val suitability = listOf(
        "horizon" to listOf("Por quanto tempo o dinheiro pode ficar investido?", "Menos de 1 ano", "1 a 3 anos", "Mais de 3 anos"),
        "tolerance" to listOf("Quanto de perda você aceita?", "Não aceito perder", "Aceito alguma perda", "Aceito grandes oscilações"),
        "experience" to listOf("Experiência com renda variável", "Nenhuma", "Alguma", "Ampla"),
    )

    const val NOT_A_TICKER = "Não encontramos este código. Os da B3 têm quatro letras ou números e a classe, como PETR4, B3SA3 ou BOVA11."
    const val NOT_A_QUANTITY = "Digite quantas, em número inteiro: de 1 a 1.000.000."
    const val NOT_UNITS = "Digite a quantia com vírgula nos decimais, por exemplo 0,5 ou 1.234,56."
    const val CONSERVATIVE = "Seu perfil é conservador: ações, FIIs, ETFs e BDRs podem perder valor. Você pode vender o que tem."

    /** What to know about an order before confirming it, or confirming it again. */
    fun standing(s: Investments.Standing): String? = when (s) {
        Investments.Standing.PRICED -> null
        Investments.Standing.RENEWED -> "O preço da tela tinha mais de dois minutos. Este é o novo: confira e confirme."
        Investments.Standing.UNANSWERED -> "Ainda não se sabe se a ordem foi feita: a resposta não chegou. O app procura por ela. " +
            "Se confirmar de novo, é a mesma ordem, e ela não é feita duas vezes."
        Investments.Standing.NOT_RECEIVED -> "A ordem não chegou à goonersPAY: nada foi comprado nem vendido. Confirme de novo se ainda quiser."
    }

    /** The owner gave up on an order whose answer was lost. */
    const val ORDER_LEFT = "A ordem pode ter sido feita. Antes de pedir outra, confira em Ordens."

    /** "hoje às 14:32", "28/12 às 10:00": a moment as the API sends it, by the phone's clock. */
    fun moment(iso: String, now: Instant, zone: ZoneId): String? = runCatching { Instant.parse(iso) }.getOrNull()?.atZone(zone)?.let {
        "${day(it.toLocalDate(), now.atZone(zone).toLocalDate())} às ${it.format(hour)}"
    }

    /** The price an estimate was made at, and when it was the last one. */
    fun lastPrice(q: InstrumentQuote, now: Instant, zone: ZoneId = ZoneId.systemDefault()): String =
        sharePrice(q.last) + moment(q.at, now, zone)?.let { " ($it)" }.orEmpty()

    /** "38.5" as "R$ 38,50", and a price with more decimals with up to four of them. */
    fun sharePrice(last: String): String {
        val places = last.substringAfter('.', "").take(4).trimEnd('0').padEnd(2, '0')
        return (last.substringBefore('.') + places.take(2)).toLongOrNull()?.let { Money(it).format() + places.drop(2) } ?: last
    }

    /** What an order moves, before anybody commits to it. */
    fun orderCost(e: OrderEstimate, today: LocalDate): String = if (e.side == "buy") "Sai da conta: cerca de ${Money(e.total).format()}"
        else "Entra na conta: cerca de ${Money(e.total).format()}, ${on(e.settlesOn, today)}"

    /** What to know before ordering: when B3 opens, or that the price is not a promise. */
    fun orderTerms(q: InstrumentQuote, e: OrderEstimate, now: Instant, zone: ZoneId = ZoneId.systemDefault()): String = when {
        !q.marketOpen -> "A B3 está fechada. " + opens(q.opensAt, now, zone)
        e.side == "buy" -> "A ordem é feita pelo preço do momento. Até a corretora responder, ${Money(e.setAside).format()} ficam reservados, e a diferença volta."
        else -> "A ordem é feita pelo preço do momento."
    }

    private fun opens(at: String?, now: Instant, zone: ZoneId) =
        at?.let { moment(it, now, zone) }?.let { "Ela abre ${if (it[0].isDigit()) "em $it" else it}." } ?: "Tente no próximo pregão."

    /** "amanhã", or "em 28/12". */
    private fun on(iso: String, today: LocalDate): String = day(iso, today).let { if (it.firstOrNull()?.isDigit() == true) "em $it" else it }

    /** An order at B3, in a line (docs/09 §5). */
    fun order(o: InvestmentOrder, today: LocalDate): String = (if (o.side == "buy") "Compra" else "Venda") + " de ${o.quantity} ${o.ticker}: " + when (o.status) {
        "processing" -> "em processamento"
        "failed" -> "não executada"
        "settled" -> "liquidada"
        else -> "liquida ${day(o.settlesOn, today)}"
    } + if (o.partial) " (só uma parte)" else ""

    /** What became of an order at B3, to the person who placed it. */
    fun orderDone(o: InvestmentOrder, today: LocalDate): String {
        val buy = o.side == "buy"
        val back = if (buy) "o resto voltou para o saldo" else "o resto continua na carteira"
        return when (o.status) {
            "processing" -> "Em processamento: a resposta da corretora ainda não chegou. " + (if (buy) "O valor fica reservado" else "As ações ficam reservadas") +
                ", e o app avisa aqui. Não peça de novo."
            "failed" -> (if (buy) "A compra não foi feita. " else "A venda não foi feita. ") + when (o.failureReason) {
                "refused" -> "A corretora não aceitou o pedido. "
                "not_received" -> "O pedido não chegou à corretora. "
                "canceled" -> "A operação da goonersPAY encerrou o pedido. "
                else -> ""
            } + if (buy) "O valor voltou para o saldo." else "As ações continuam na carteira."
            else -> (if (buy) "Comprado: ${o.quantity} ${o.ticker} por ${Money(o.total).format()}."
                else "Vendido: ${o.quantity} ${o.ticker}. O dinheiro, ${Money(o.total).format()}, ${if (o.status == "settled") "já está na conta" else "entra na conta ${on(o.settlesOn, today)}"}.") +
                if (o.partial) " Só esta parte foi negociada; $back." else ""
        }
    }

    /** What became of a payout (docs/02 §7.2). */
    fun payout(p: Payout): String {
        val amount = Money(p.amount).format()
        return when (p.status) {
            "paid" -> "Saque de $amount enviado."
            "processing" -> "Saque de $amount em andamento: a resposta do banco ainda não chegou. O valor fica reservado, e o app avisa aqui. Não peça de novo."
            else -> "O saque de $amount não foi feito. O valor voltou para o saldo." + p.failureDetail?.let { " O banco disse: $it." }.orEmpty()
        }
    }

    private val weekly = listOf("toda segunda-feira", "toda terça-feira", "toda quarta-feira", "toda quinta-feira", "toda sexta-feira", "todo sábado", "todo domingo")

    /** What a standing payout does (docs/02 §7.3), in the sentence the platform writes to the merchant too. */
    fun standing(t: PayoutTerms): String {
        val on = when (t.frequency) {
            "weekly" -> weekly[(t.weekday ?: 1) - 1]
            "monthly" -> "todo mês, no dia ${t.day}${if ((t.day ?: 0) > 28) " (ou no último dia do mês)" else ""},"
            else -> "todo dia"
        }
        val key = t.destination.key
        val to = when (t.destination.keyType) {
            "cnpj" -> key.replace(Regex("^(..)(...)(...)(....)(..)$"), "CNPJ $1.$2.$3/$4-$5")
            "cpf" -> key.replace(Regex("^(...)(...)(...)(..)$"), "CPF $1.$2.$3-$4")
            "phone" -> "do telefone $key"
            else -> key
        }
        return "$on às ${t.time}, ${if (t.keep > 0) "o que passar de ${Money(t.keep).format()}" else "todo o saldo disponível"} vai para a chave Pix $to" +
            if (t.minimum > PayoutTerms.LEAST) ", se der pelo menos ${Money(t.minimum).format()}" else ""
    }

    private val skipped = mapOf(
        "below_minimum" to "o saldo não dava para um saque",
        "payouts_frozen" to "as saídas de dinheiro da loja estavam paradas",
        "merchant_not_active" to "a loja estava com restrições",
    )

    /** What became of a standing payout's last date. */
    fun standingRun(r: PayoutRun, zone: ZoneId = ZoneId.systemDefault()): String {
        if (r.result == "skipped") return "Em ${moment(r.at, zone)}, nada saiu: ${skipped[r.reason] ?: r.reason}."
        return "Em ${moment(r.at, zone)}, o saque de ${Money(r.amount).format()} " + when (r.result) {
            "paid" -> "caiu na conta."
            "processing" -> "saiu, e falta a resposta do banco."
            else -> "não foi feito, e o valor voltou para o saldo."
        }
    }

    private val ended = mapOf(
        "device_revoked" to "o celular que o programou não fala mais pela loja. Programe de novo, se ainda quiser.",
        "destination_refused" to "o banco não aceitou os últimos três. Confira a chave Pix e programe de novo.",
        "merchant_closed" to "a loja foi encerrada.",
    )

    /** Why a standing payout ended, when nobody asked for it; null when somebody did, or it goes on. */
    fun standingEnd(p: PayoutSchedule?): String? = ended[p?.endedReason]?.let { "O saque programado parou: $it" }

    fun standingNext(p: PayoutSchedule, zone: ZoneId = ZoneId.systemDefault()): String = "Próximo: ${moment(p.nextPayoutAt.orEmpty(), zone)}."

    /** What a standing payout is, before there is one; and what is asked before it is set up or stopped. */
    const val STANDING = "No dia e na hora escolhidos, o que estiver disponível sai sozinho por Pix. Nada é antecipado, então não há tarifa."
    const val STANDING_LASTS = "Vale até alguém parar ou trocar."
    const val STANDING_STOP = "Parar o saque programado? O dinheiro fica no saldo."

    // ---- past sales and statements, kept on the phone (docs/03 §7.2) ----

    const val RECORDS_ABOUT = "As vendas e os extratos dos últimos ${Records.DAYS} dias ficam guardados neste celular e abrem também sem internet."

    /** "12 vendas · R$ 1.234,56". */
    fun sold(count: Int, gross: Money): String = (if (count == 1) "1 venda" else "$count vendas") + " · " + gross.format()

    /** From when a day's sales are, when the platform was not asked just now. */
    fun kept(d: RecordedDay?, now: Instant, zone: ZoneId): String = when {
        d == null || d.asked == 0L -> "Sem conexão. Aqui aparecem só as vendas feitas neste celular."
        else -> "Guardado neste celular ${moment(Instant.ofEpochSecond(d.asked).toString(), now, zone)}." + if (d.whole) "" else " O que veio depois pode faltar."
    }

    /** "Crédito · Visa •••• 1111 · 3×": how a sale was paid. */
    fun paidBy(p: PaymentIntent): String {
        val card = p.latestAttempt?.card?.takeIf { it.last4.isNotEmpty() }?.let { "${it.brand.replaceFirstChar { c -> c.uppercase() }} •••• ${it.last4}" }
        return listOfNotNull(Today.method(p.method), card, p.installments?.count?.takeIf { it > 1 }?.let { "$it×" }).joinToString(" · ")
    }

    /** Under a day's sales: the cash is in this phone's journal, and nowhere in the list. */
    fun cashApart(count: Int, gross: Money): String =
        if (count == 0) "As vendas em dinheiro não entram nesta lista." else "Em dinheiro, neste celular: ${sold(count, gross)}, fora desta lista."

    /** Statements that did not pass their checks on this phone; [days] as the API writes them. */
    fun failedStatements(days: List<String>, today: LocalDate): String =
        if (days.size == 1) "O extrato de ${day(days[0], today)} não conferiu. Não use esse extrato e fale com o suporte."
        else "${days.size} extratos não conferiram: ${days.joinToString(", ") { day(it, today) }}. Não use esses extratos e fale com o suporte."

    /** Sales of this phone that a statement should have had by now. */
    fun unlisted(sales: Collection<OwnSale>, today: LocalDate): String {
        val total = Money(sales.sumOf { it.centavos }).format()
        val first = day(Records.brasiliaDay(sales.minOf { it.at }), today)
        return (if (sales.size == 1) "1 venda feita neste celular falta nos extratos, ou está lá com outro valor: $total, $first."
            else "${sales.size} vendas feitas neste celular faltam nos extratos, ou estão lá com outro valor: $total no total, a primeira $first.") + " Fale com o suporte."
    }

    /** Beside one of those. */
    const val UNLISTED = "Falta no extrato, ou está lá com outro valor. Fale com o suporte."

    // ---- payment links and what the shop shows of itself (docs/05 §2.10), in the web console's words ----

    private val links = mapOf("open" to "Aberto", "paid" to "Pago", "expired" to "Venceu", "closed" to "Encerrado")

    /** How a link stands. What one customer owes is waited for. */
    fun link(l: PaymentLink): String = if (l.open && l.singleUse) "Aguardando" else links[l.status] ?: l.status

    /** What came in through a link that anybody may pay; null for one that is paid once. */
    fun linkPaid(l: PaymentLink): String? = when {
        l.singleUse -> null
        l.payments.count == 0 -> "Nenhum pagamento ainda"
        else -> "${l.payments.count} ${if (l.payments.count == 1) "pagamento" else "pagamentos"}, ${Money(l.payments.amount).format()}"
    }

    /** What the shop writes to a customer with a link: the address comes last, so that every messenger finds it. */
    fun linkMessage(shop: String, l: PaymentLink): String = "$shop: ${l.title}, ${Money(l.amount).format()}. Pague com Pix em ${l.url}"

    const val LINK_ABOUT = "O cliente abre o endereço em qualquer celular, vê a loja e o valor, e paga com Pix. O preço não muda depois: para outro preço, faça outro link."
    const val LINK_SCAN = "Aponte a câmera do celular e pague com Pix."
    const val LINK_SECRET = "Mande só a quem vai pagar: o link vale uma vez, e o endereço não dá para adivinhar."
    fun linkUntil(l: PaymentLink, zone: ZoneId = ZoneId.systemDefault()): String? = l.expiresAt?.takeIf { l.open }?.let { "Vale até ${moment(it, zone)}." }
    fun closeLink(l: PaymentLink): String = if (l.singleUse) "Encerrar este link? O cliente não consegue mais pagar por ele."
        else "Encerrar este link? Ninguém mais começa a pagar por ele. Um link encerrado não volta."
    const val LINK_CLOSED = "O endereço continua no ar e diz ao cliente que não recebe mais."
    const val NO_TITLE = "Falta dizer o que está sendo pago. Nada foi feito. Escreva um título de até 80 letras."

    /** What the shop's public name does, or what gives it one. */
    fun publicName(p: PublicProfile): String = p.linksUrl?.let { "Os endereços começam com $it/. Quem já tem um endereço continua pagando por ele se o nome mudar." }
        ?: "O primeiro link dá à loja um nome tirado do nome dela. Se preferir, escolha antes."
    const val NAME_CHANGED = "Os links novos já saem com ele. Uma loja pode ter até cinco nomes, e nenhum passa para outra."

    /** What the owner's signature under the shop's profile does. */
    const val PROFILE_ABOUT = "Clientes que usam Nostr encontram a loja por este endereço e conferem que ele é dela. O perfil é público, assinado com a chave raiz."
    const val PROFILE_OUT = "O perfil público da loja está no ar no Nostr, assinado pelo dono."
    const val PROFILE_OLD = "O perfil público da loja no Nostr ainda diz o que valia antes. Confira o novo e assine de novo."
    const val PROFILE_WITHDRAW = "Tirar o perfil do ar? A goonersPAY deixa de confirmar o endereço da loja no Nostr. O nome e os links continuam."
    const val PROFILE_UNKNOWN = "Esta versão do app não conhece o perfil que a goonersPAY propõe. Nada foi assinado. Atualize o app."

    /** What the shop's profile will say, line by line, before the owner signs it. */
    fun profile(p: ProfileContent): List<Pair<String, String>> = listOfNotNull(
        "Nome" to p.displayName,
        "Endereço no Nostr" to p.nip05,
        p.cnpj?.let { "CNPJ" to it },
        p.city.takeIf { it.isNotEmpty() }?.let { "Cidade" to it },
        p.methods.takeIf { it.isNotEmpty() }?.let { m -> "Recebe por" to m.joinToString(", ") { methods[it] ?: it } },
        "Recibos assinados por" to p.receipts.signer,
        p.receipts.relays.takeIf { it.isNotEmpty() }?.let { "Relays" to it.joinToString(", ") },
    )
    private val methods = mapOf("card_present" to "cartão", "card" to "cartão pela internet", "pix" to "Pix", "payment_link" to "link de pagamento")

    const val NOT_REAIS = "Digite o valor em reais, por exemplo 150,00."
    const val NOT_A_DAY = "Digite o dia do mês, de 1 a 31."
    const val NO_KEY = "Digite a chave Pix."

    /** Money waits: another phone of the shop was stopped (docs/02 §8.10), or the merchant's root key changed or is being replaced (docs/03 §4.4). */
    private fun frozen(detail: String, zone: ZoneId): String {
        val until = Regex("until (\\d\\S+Z)").find(detail)?.groupValues?.get(1)
            ?: return "Os saques estão parados enquanto a chave da loja é trocada. As vendas continuam. Fale com o suporte."
        return if ("another one was stopped" in detail) {
            "Um aparelho da loja foi parado por outro, e os saques esperam o dono confirmar em Aparelhos, no celular dele. Sem resposta, voltam em ${moment(until, zone)}. As vendas continuam."
        } else {
            "Os saques voltam em ${moment(until, zone)}. A chave da loja foi trocada, e o dinheiro espera um dia por segurança. As vendas continuam."
        }
    }

    /** A moment of the platform's, on this phone's clock: "24/12 às 14:32". */
    private fun moment(at: String, zone: ZoneId): String =
        runCatching { DateTimeFormatter.ofPattern("dd/MM 'às' HH:mm").withZone(zone).format(Instant.parse(at)) }.getOrDefault(at)

    /** An API failure as a calm sentence. */
    fun calm(status: Int, detail: String?, zone: ZoneId = ZoneId.systemDefault(), code: String? = null, now: Instant = Instant.now()): String {
        val d = detail.orEmpty()
        return when {
            code == "market_closed" -> "A B3 está fechada. Nada foi pedido. " + opens(d.substringAfterLast(" at ", "").ifEmpty { null }, now, zone)
            code == "unlisted_instrument" -> NOT_A_TICKER
            code == "investor_profile_missing" -> "Falta o perfil de investidor. Nada foi pedido. O dono responde três perguntas em Ativos."
            code == "investor_profile_unsuitable" -> "$CONSERVATIVE Se isso mudou, responda as perguntas de novo."
            code == "not_configured" -> "A goonersPAY ainda não oferece isto na sua loja. Nada foi feito."
            code == "step_up_required" -> NOT_CONFIRMED
            code == "device_in_doubt" -> FORKED
            code == "merchant_not_active" -> "A loja não pode receber nem sacar agora. Nada foi feito. Fale com o suporte."
            code == "already_paid" || status == 409 && d.endsWith(" was already paid") -> "O cliente já tinha pago. O link já acabou, e a venda está em Dinheiro."
            "too many links with this title" in d -> "Já há muitos links com este título. Nada foi feito. Escreva outro."
            status == 409 && d.endsWith(" is taken") -> "Este nome já é de outra loja. Nada mudou. Escolha outro."
            status == 409 && d.endsWith(" was withdrawn") -> "Este nome não pode mais ser usado. Nada mudou. A operação da goonersPAY o retirou; escolha outro."
            "a shop has at most" in d -> "Esta loja já teve cinco nomes. Nada mudou. Ela pode voltar a um que já foi dela."
            status == 409 && "already revoked" in d -> "Este aparelho já estava parado."
            status == 409 && "payout has already ended" in d -> "Este saque programado já tinha parado."
            "payouts are frozen" in d -> frozen(d, zone)
            status == 409 && "root key" in d -> "A chave da loja está sendo trocada. Até lá, só entram aparelhos com o código que o suporte entrega ao dono."
            status == 0 -> "Sem resposta da goonersPAY. Confira a internet e tente de novo: o mesmo pedido não é feito duas vezes."
            status == 401 -> "A sessão deste aparelho terminou. Nada mudou. Abra o app de novo."
            status == 403 -> "Este aparelho não pode fazer isso. Peça ao dono da loja."
            status == 410 -> "A cotação expirou. O preço anterior não vale mais: peça outra."
            status == 409 && "request a new quote" in d -> "Esta cotação não vale mais. Nada saiu. O saldo mudou desde então: peça outra."
            " owes " in d -> "Nada saiu. " + owes(d.substringAfter(" owes ").takeWhile { it.isDigit() }.toLongOrNull() ?: 0)
            "within the merchant's limit" in d -> "O valor passa do que pode ser antecipado agora. Nada foi cobrado. Use um valor menor ou espere a data das vendas."
            " held, " in d -> "Você não tem tantas na carteira. Nada foi vendido."
            "insufficient funds" in d || "holds less than" in d -> "Saldo insuficiente. Nada foi cobrado. Use um valor menor."
            " trades at least " in d -> "Quantia pequena demais. Nada foi cobrado. O mínimo na corretora é " +
                d.substringAfter(" trades at least ").replace(" and ", " e ").replace(Regex("(\\d)\\.(\\d)"), "$1,$2") + "."
            "already used" in d -> "Este pedido já foi feito. Confira o extrato em Dinheiro antes de repetir."
            "still in progress" in d -> "Este pedido ainda está em andamento. Espere um instante e confira."
            status == 422 && "destination.key " in d -> "A chave Pix não confere com o tipo escolhido. Nada saiu. Confira o tipo e a chave."
            ": title says what" in d -> NO_TITLE
            " above the limit of " in d -> "Valor alto demais. Nada foi feito. O máximo por pagamento é ${Money(d.substringAfter(" limit of ").takeWhile { it.isDigit() }.toLongOrNull() ?: 0).format()}."
            ": name has " in d -> "Este nome não serve. Nada mudou. Use de 3 a 30 letras minúsculas sem acento, números e hífens."
            " is kept free," in d -> "Este nome é reservado. Nada mudou. Um cliente o tomaria por outra empresa; escolha outro."
            ": event: " in d -> "A goonersPAY não aceitou a assinatura. Nada foi publicado. Confira a data e a hora do celular, atualize o app e tente de novo."
            status == 422 -> "Algo no pedido não confere: $d"
            status == 409 -> "Não foi possível agora: $d"
            status == 503 -> "Um parceiro não respondeu. Tente de novo em instantes: o mesmo pedido não é feito duas vezes."
            else -> "A goonersPAY não concluiu o pedido. Tente de novo: o mesmo pedido não é feito duas vezes. (HTTP $status)"
        }
    }
}
