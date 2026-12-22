package br.com.gooners.pay.core.wording

import br.com.gooners.pay.core.Money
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
        "crypto_withdrawal_reversed" to "Envio de cripto devolvido", "conversion" to "Conversão", "fx_credit" to "Recebido do exterior",
        "international_payout" to "Pagamento no exterior", "international_payout_reversed" to "Pagamento no exterior devolvido",
        "investment_buy" to "Compra na B3", "investment_settlement" to "Liquidação na B3",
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
            status == 0 -> "Sem conexão com a goonersPAY. Nada foi enviado. Confira a internet e tente de novo."
            status == 401 -> "A sessão deste aparelho terminou. Nada mudou. Abra o app de novo."
            status == 403 -> "Este aparelho não pode fazer isso. Peça ao dono da loja."
            status == 410 -> "A cotação expirou. O preço anterior não vale mais: peça outra."
            "within the merchant's limit" in d -> "O valor passa do que pode ser antecipado agora. Nada foi cobrado. Use um valor menor ou espere a data das vendas."
            "insufficient funds" in d || "holds less than" in d -> "Saldo insuficiente. Nada foi cobrado. Use um valor menor."
            status == 422 -> "Algo no pedido não confere: $d"
            status == 409 -> "Não foi possível agora: $d"
            status == 503 -> "Um parceiro não respondeu. Nenhum dinheiro saiu. Tente de novo em instantes."
            else -> "A goonersPAY não concluiu o pedido. Nada foi cobrado. Tente de novo. (HTTP $status)"
        }
    }
}
