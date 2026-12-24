package br.com.gooners.pay.core

import org.junit.Assert.assertEquals
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test
import java.time.ZoneId

class MoneyTest {
    @Test
    fun parsesWhatPeopleType() {
        mapOf("150" to 15000L, "150,5" to 15050L, "150,05" to 15005L, " 0,99 " to 99L, "1.234,56" to 123456L, "1.234.567" to 123456700L)
            .forEach { (s, want) -> assertEquals(s, want, Money.parseReais(s)?.centavos) }
        listOf("", ",50", "1,234", "12.34", "1.23,00", "abc", "-5", "1,2,3", "12345678901").forEach { assertNull(it, Money.parseReais(it)) }
    }

    @Test
    fun keypadEntry() {
        var m = Money.zero()
        listOf(1, 2, 9, 9, 0).forEach { m = m.typed(it) }
        assertEquals(12990L, m.centavos)
        assertEquals(1299L, m.backspace().centavos)
    }

    /** Spoken amounts (docs/06 §4); the iOS kit is held to the same table. */
    @Test
    fun spokenAmounts() {
        mapOf(
            12990L to "cento e vinte e nove reais e noventa centavos", 100L to "um real", 1L to "um centavo", 0L to "zero real",
            10000L to "cem reais", 10100L to "cento e um reais", 99L to "noventa e nove centavos", 2000L to "vinte reais",
            100000L to "mil reais", 110000L to "mil e cem reais", 102000L to "mil e vinte reais", 123456L to "mil duzentos e trinta e quatro reais e cinquenta e seis centavos",
            200000000L to "dois milhões de reais", 100000000L to "um milhão de reais", 250000000L to "dois milhões e quinhentos mil reais",
            99999999L to "novecentos e noventa e nove mil novecentos e noventa e nove reais e noventa e nove centavos", 1400L to "catorze reais",
            -500L to "menos cinco reais",
        ).forEach { (c, want) -> assertEquals(want, Money(c).spoken()) }
    }

    @Test
    fun wording() {
        val today = java.time.LocalDate.of(2026, 10, 31)
        val w = br.com.gooners.pay.core.wording.Wording
        assertEquals("hoje", w.day(today, today))
        assertEquals("amanhã", w.day("2026-11-01", today))
        assertEquals("ontem", w.day("2026-10-30", today))
        assertEquals("28/11", w.day("2026-11-28", today))
        assertEquals("04/01/2027", w.day("2027-01-04", today))
        assertEquals("Compra na B3", w.entry("investment_buy"))
        assertEquals("something new", w.entry("something_new"))
        assertEquals(null, w.saleNote(0, false))
        assertEquals("Mais R$ 12,00 na reserva de garantia. Em Dinheiro você vê quando ela volta.", w.saleNote(1200, false)?.replace('\u00a0', ' '))
        assertTrue(w.saleNote(1200, true)!!.contains("sem tarifa de antecipação"))
        assertTrue(w.calm(422, "insufficient funds: available 0 plus the 5000 that can be advanced within the merchant's limit is less than 9000").contains("antecipado agora"))
        assertTrue(w.calm(422, "insufficient funds: the wallet holds less than 10").startsWith("Saldo insuficiente."))
        assertEquals("A loja deve R$ 1.370,00: uma contestação ou um Pix devolvido foi maior que o saldo. As próximas vendas pagam isso primeiro.", w.owes(137_000).replace('\u00a0', ' '))
        assertEquals("Nada saiu. " + w.owes(137_000), w.calm(422, "insufficient funds: the merchant owes 137000, which its next credits pay first"))
        assertTrue(w.calm(409, "conflict: the balance changed, and what the quote counted on is no longer there; request a new quote").endsWith("peça outra."))
        assertEquals("Quantia pequena demais. Nada foi cobrado. O mínimo na corretora é 0,00001 BTC e R$ 10,00.",
            w.calm(422, "invalid request: the amount is too small to convert: the exchange trades at least 0.00001 BTC and R$ 10.00"))
        // Without the platform.
        assertEquals("Sem resposta da goonersPAY. O cartão precisa da internet; Pix e dinheiro continuam.", w.offline(pix = true))
        assertEquals("Sem resposta da goonersPAY. Cartão e Pix precisam da internet; dinheiro continua.", w.offline(pix = false))
        assertEquals("O cliente pagou um valor diferente do pedido, que era R$ 45,00.", w.otherAmount(Money(4_500)).replace('\u00a0', ' '))
        assertEquals("As chaves deste aparelho serão apagadas.", w.unpair(false, br.com.gooners.pay.core.api.CashTotal()))
        assertEquals("As chaves deste aparelho serão apagadas. Sem a chave raiz anotada, você não poderá autorizar novos aparelhos. " +
            "Vendas em dinheiro que a goonersPAY ainda não recebeu se perdem: R$ 42,50. Para guardá-las, conecte antes.",
            w.unpair(true, br.com.gooners.pay.core.api.CashTotal(2, 4_250)).replace('\u00a0', ' '))
        // What became of a conversion, of an order at B3 and of a payout.
        val bought = br.com.gooners.pay.core.api.Conversion("cv_1", "buy", "BTC", "0.00143", 50_000, 500, 0, 50_500, "350000", status = "executed", expiresAt = "")
        assertEquals("Comprado: 0,00143 BTC.", w.conversion(bought))
        assertEquals("Vendido: 0,00143 BTC. Só esta parte foi negociada; o resto voltou para o saldo.", w.conversion(bought.copy(side = "sell", partial = true)))
        assertTrue(w.conversion(bought.copy(status = "processing")).let { it.startsWith("Em processamento") && it.endsWith("Não peça de novo.") })
        assertEquals("A conversão não foi feita. A quantia voltou para o saldo.", w.conversion(bought.copy(status = "failed")))
        val order = br.com.gooners.pay.core.api.InvestmentOrder("inv_1", "PETR4", "buy", 130, 5_000, "executed", "2026-11-01")
        assertEquals("Compra de 130 PETR4: liquida amanhã", w.order(order, today))
        assertEquals("Venda de 130 PETR4: em processamento", w.order(order.copy(side = "sell", status = "processing"), today))
        assertEquals("Compra de 130 PETR4: não executada", w.order(order.copy(status = "failed"), today))
        orders(order, today)
        val payout = br.com.gooners.pay.core.api.Payout("po_1", "paid", 150_00)
        fun said(p: br.com.gooners.pay.core.api.Payout) = w.payout(p).replace('\u00a0', ' ')
        assertEquals("Saque de R$ 150,00 enviado.", said(payout))
        assertTrue(said(payout.copy(status = "processing")).let { it.startsWith("Saque de R$ 150,00 em andamento") && it.endsWith("Não peça de novo.") })
        assertEquals("O saque de R$ 150,00 não foi feito. O valor voltou para o saldo.", said(payout.copy(status = "failed")))
        assertEquals("O saque de R$ 150,00 não foi feito. O valor voltou para o saldo. O banco disse: Conta de destino encerrada.",
            said(payout.copy(status = "failed", failureDetail = "Conta de destino encerrada")))
        assertEquals("Sem resposta da goonersPAY. Confira a internet e tente de novo: o mesmo pedido não é feito duas vezes.", w.calm(0, null))
        assertTrue(w.calm(503, "x").contains("não é feito duas vezes"))
        assertTrue(w.calm(409, "conflict: quote not found or already used").startsWith("Este pedido já foi feito."))
        assertTrue(w.calm(409, "A request with this key is still in progress").startsWith("Este pedido ainda está em andamento."))
        assertEquals("Os saques voltam em 23/12 às 09:15. A chave da loja foi trocada, e o dinheiro espera um dia por segurança. As vendas continuam.",
            w.calm(409, "payouts are frozen until 2026-12-23T12:15:00Z: the merchant's root key changed", ZoneId.of("America/Sao_Paulo")))
        assertTrue(w.calm(409, "payouts are frozen while the merchant's root key is replaced").startsWith("Os saques estão parados"))
        assertTrue(w.calm(409, "conflict: the merchant's root key is being replaced; phones enroll with the code operations give out").contains("o suporte entrega ao dono"))
    }

    /** The console's cases (tools/check.mjs). */
    @Test
    fun unitsAreNeverGuessed() {
        mapOf("0,5" to "0.5", "1.234,56" to "1234.56", "0.001" to "0.001", "1.5" to "1.5", "100.00" to "100.00", "1.000.000" to "1000000", " 7 " to "7")
            .forEach { (typed, units) -> assertEquals(typed, units, Money.parseUnits(typed)) }
        listOf("1.000", "12.345", "", "-1", "1,2,3", "abc").forEach { assertEquals(it, null, Money.parseUnits(it)) }
    }

    /** An order at B3: what it costs before, and what became of it after. */
    private fun orders(o: br.com.gooners.pay.core.api.InvestmentOrder, today: java.time.LocalDate) {
        val w = br.com.gooners.pay.core.wording.Wording
        fun String.plain() = replace('\u00a0', ' ')
        val now = java.time.Instant.parse("2026-10-31T18:00:00Z")
        val brt = ZoneId.of("America/Sao_Paulo")
        assertEquals("Compra de 30 PETR4: liquida amanhã (só uma parte)", w.order(o.copy(quantity = 30, partial = true), today))
        assertEquals("Comprado: 130 PETR4 por R$ 50,00.", w.orderDone(o, today).plain())
        assertEquals("Vendido: 130 PETR4. O dinheiro, R$ 50,00, entra na conta amanhã.", w.orderDone(o.copy(side = "sell"), today).plain())
        assertEquals("Vendido: 130 PETR4. O dinheiro, R$ 50,00, já está na conta.", w.orderDone(o.copy(side = "sell", status = "settled"), today).plain())
        assertEquals("Vendido: 100 PETR4. O dinheiro, R$ 50,00, entra na conta em 04/11. Só esta parte foi negociada; o resto continua na carteira.",
            w.orderDone(o.copy(side = "sell", quantity = 100, partial = true, settlesOn = "2026-11-04"), today).plain())
        assertTrue(w.orderDone(o.copy(status = "processing"), today).let { "O valor fica reservado" in it && it.endsWith("Não peça de novo.") })
        assertTrue("As ações ficam reservadas" in w.orderDone(o.copy(side = "sell", status = "processing"), today))
        assertEquals("A compra não foi feita. A corretora não aceitou o pedido. O valor voltou para o saldo.", w.orderDone(o.copy(status = "failed", failureReason = "refused"), today))
        assertEquals("A venda não foi feita. As ações continuam na carteira.", w.orderDone(o.copy(side = "sell", status = "failed"), today))
        val e = br.com.gooners.pay.core.api.OrderEstimate("buy", 150, 577_500, 174, 577_674, 589_224, "2026-11-04")
        val q = br.com.gooners.pay.core.api.InstrumentQuote("PETR4", "PETROBRAS PN", "38.50", "2026-10-31T17:32:00Z", estimate = e)
        assertEquals("R$ 38,50 (hoje às 14:32)", w.lastPrice(q, now, brt).plain())
        assertEquals("R$ 1.234,00 (ontem às 17:00)", w.lastPrice(q.copy(last = "1234", at = "2026-10-30T20:00:00Z"), now, brt).plain())
        assertEquals("R$ 0,1235", w.lastPrice(q.copy(last = "0.1235", at = ""), now, brt).plain())
        assertEquals("R$ 38,505", w.sharePrice("38.5050").plain())
        assertEquals("?", w.sharePrice("?"))
        assertEquals("Sai da conta: cerca de R$ 5.776,74", w.orderCost(e, today).plain())
        assertEquals("Entra na conta: cerca de R$ 5.773,26, em 04/11", w.orderCost(e.copy(side = "sell", total = 577_326), today).plain())
        assertTrue("R$ 5.892,24 ficam reservados" in w.orderTerms(q, e, now, brt).plain())
        assertEquals("A ordem é feita pelo preço do momento.", w.orderTerms(q, e.copy(side = "sell"), now, brt))
        assertEquals("A B3 está fechada. Ela abre em 03/11 às 10:00.", w.orderTerms(q.copy(marketOpen = false, opensAt = "2026-11-03T13:00:00Z"), e, now, brt))
        assertEquals("A B3 está fechada. Nada foi pedido. Ela abre amanhã às 10:00.",
            w.calm(409, "B3 is closed: it opens at 2026-11-01T13:00:00Z", brt, "market_closed", now))
        assertEquals("A B3 está fechada. Nada foi pedido. Tente no próximo pregão.", w.calm(409, "B3 is closed", brt, "market_closed", now))
        assertEquals(w.NOT_A_TICKER, w.calm(422, "not listed at B3: XXXX3", code = "unlisted_instrument"))
        assertTrue(w.calm(404, "no investor profile", code = "investor_profile_missing").startsWith("Falta o perfil de investidor."))
        assertTrue(w.calm(409, "the investor profile does not fit", code = "investor_profile_unsuitable").startsWith("Seu perfil é conservador"))
        assertTrue(w.calm(503, "no broker is configured", code = "not_configured").endsWith("Nada foi feito."))
        assertEquals("Você não tem tantas na carteira. Nada foi vendido.", w.calm(422, "insufficient funds: 100 PETR4 held, 151 to sell", code = "insufficient_funds"))
        val none = br.com.gooners.pay.core.api.Portfolio()
        val some = none.copy(positions = listOf(br.com.gooners.pay.core.api.Position("PETR4", quantity = 1, cost = 1)))
        assertEquals("A goonersPAY ainda não oferece a B3 na sua loja.", w.shares(some.copy(available = false), owner = true))
        assertTrue(w.shares(some, owner = false)!!.endsWith("é no celular do dono."))
        assertTrue(w.shares(none, owner = true)!!.startsWith("Sem ações"))
        assertEquals(null, w.shares(some, owner = true))
        assertEquals(listOf("horizon", "tolerance", "experience"), w.suitability.map { it.first })
        assertTrue(w.suitability.all { it.second.size == 4 })
    }
}

