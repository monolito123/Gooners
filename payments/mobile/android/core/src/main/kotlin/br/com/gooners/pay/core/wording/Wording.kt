package br.com.gooners.pay.core.wording

import br.com.gooners.pay.core.Money
import br.com.gooners.pay.core.api.CashTotal
import br.com.gooners.pay.core.api.Conversion
import br.com.gooners.pay.core.api.InvestmentOrder
import br.com.gooners.pay.core.api.Payout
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

    /** What the rolling reserve is for, beside its amount. */
    const val RESERVE = "Parte de cada antecipação fica guardada para cobrir contestações e volta para o saldo nestas datas:"

    /** What a phone that lost its place on the merchant's list says at login. */
    const val REMOVED = "Este aparelho não está na lista da loja. Peça ao dono para adicioná-lo, ou cancele o pareamento e use um código novo."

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

    /** An order at B3, in a line (docs/09 §5). */
    fun order(o: InvestmentOrder, today: LocalDate): String = (if (o.side == "buy") "Compra" else "Venda") + " de ${o.quantity} ${o.ticker}: " + when (o.status) {
        "processing" -> "em processamento"
        "failed" -> "não executada"
        "settled" -> "liquidada"
        else -> "liquida ${day(o.settlesOn, today)}"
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

    /** Money waits after the merchant's root key changed, or while it is replaced (docs/03 §4.4). */
    private fun frozen(detail: String, zone: ZoneId): String {
        val until = Regex("until (\\S+Z)").find(detail)?.let { runCatching { Instant.parse(it.groupValues[1]) }.getOrNull() }
            ?: return "Os saques estão parados enquanto a chave da loja é trocada. As vendas continuam. Fale com o suporte."
        val day = DateTimeFormatter.ofPattern("dd/MM 'às' HH:mm").withZone(zone).format(until)
        return "Os saques voltam em $day. A chave da loja foi trocada, e o dinheiro espera um dia por segurança. As vendas continuam."
    }

    /** An API failure as a calm sentence. */
    fun calm(status: Int, detail: String?, zone: ZoneId = ZoneId.systemDefault()): String {
        val d = detail.orEmpty()
        return when {
            "payouts are frozen" in d -> frozen(d, zone)
            status == 409 && "root key" in d -> "A chave da loja está sendo trocada. Até lá, só entram aparelhos com o código que o suporte entrega ao dono."
            status == 0 -> "Sem resposta da goonersPAY. Confira a internet e tente de novo: o mesmo pedido não é feito duas vezes."
            status == 401 -> "A sessão deste aparelho terminou. Nada mudou. Abra o app de novo."
            status == 403 -> "Este aparelho não pode fazer isso. Peça ao dono da loja."
            status == 410 -> "A cotação expirou. O preço anterior não vale mais: peça outra."
            "within the merchant's limit" in d -> "O valor passa do que pode ser antecipado agora. Nada foi cobrado. Use um valor menor ou espere a data das vendas."
            "insufficient funds" in d || "holds less than" in d -> "Saldo insuficiente. Nada foi cobrado. Use um valor menor."
            " trades at least " in d -> "Quantia pequena demais. Nada foi cobrado. O mínimo na corretora é " +
                d.substringAfter(" trades at least ").replace(" and ", " e ").replace(Regex("(\\d)\\.(\\d)"), "$1,$2") + "."
            "already used" in d -> "Este pedido já foi feito. Confira o extrato em Dinheiro antes de repetir."
            "still in progress" in d -> "Este pedido ainda está em andamento. Espere um instante e confira."
            status == 422 -> "Algo no pedido não confere: $d"
            status == 409 -> "Não foi possível agora: $d"
            status == 503 -> "Um parceiro não respondeu. Tente de novo em instantes: o mesmo pedido não é feito duas vezes."
            else -> "A goonersPAY não concluiu o pedido. Tente de novo: o mesmo pedido não é feito duas vezes. (HTTP $status)"
        }
    }
}
