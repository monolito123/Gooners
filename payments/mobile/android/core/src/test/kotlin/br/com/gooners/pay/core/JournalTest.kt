package br.com.gooners.pay.core

import br.com.gooners.pay.core.api.CashTotal
import br.com.gooners.pay.core.journal.Journal
import br.com.gooners.pay.core.journal.JournalStatus
import br.com.gooners.pay.core.journal.JournalStore
import br.com.gooners.pay.core.journal.MemoryJournalStore
import br.com.gooners.pay.core.nostr.NostrKeys
import kotlinx.serialization.json.Json
import kotlinx.serialization.json.jsonObject
import kotlinx.serialization.json.jsonPrimitive
import kotlinx.serialization.json.long
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test
import java.time.LocalDate

class JournalTest {
    private val device = NostrKeys.generate()
    private val root = NostrKeys.generate()

    @Test
    fun entriesChainBeforeTheKeyIsUnwrapped() {
        val store = MemoryJournalStore()
        var now = 1_793_295_000L
        val j = Journal(store, device.publicKeyHex, root.publicKeyHex, "0.1.0", { now })
        val a = j.append("session_start")
        now += 5
        val b = j.append("tap_started", Journal.amount(4590))
        val c = j.append("auth_result")
        fun content(e: br.com.gooners.pay.core.nostr.Event) = Json.parseToJsonElement(e.content).jsonObject
        assertEquals("null", content(a)["prev"].toString())
        assertEquals(a.id, content(b)["prev"]!!.jsonPrimitive.content)
        assertEquals(b.id, content(c)["prev"]!!.jsonPrimitive.content)
        assertEquals(3L, content(c)["seq"]!!.jsonPrimitive.long)
        assertTrue(j.toUpload().isEmpty()) // nothing is sent unsigned
        assertEquals(3, j.unsignedCount)

        assertEquals(3, j.signPending(device))
        val signed = j.toUpload()
        assertEquals(listOf(a.id, b.id, c.id), signed.map { it.id }) // signing does not change IDs
        assertTrue(signed.all { it.verify() })

        // The journal survives a restart, and the platform asks again for entry 2.
        val again = Journal(store, device.publicKeyHex, root.publicKeyHex, "0.1.0", { now })
        again.record(signed, JournalStatus("platform_behind", missing = listOf(listOf(2L, 2L))))
        assertEquals(listOf(b.id), again.toUpload().map { it.id })
        again.record(listOf(signed[1]), JournalStatus("consistent"))
        assertTrue(again.toUpload().isEmpty())
        assertEquals(c.id, again.head)
        val d = again.append("session_end")
        assertEquals(c.id, content(d)["prev"]!!.jsonPrimitive.content)
    }

    /** The day's cash: what the platform has not heard of yet is what this phone adds to its total. */
    @Test
    fun cashIsCountedOnce() {
        var now = 1_793_295_000L // 29/10/2026 14:30 in Brasília
        val j = Journal(MemoryJournalStore(), device.publicKeyHex, root.publicKeyHex, "0.1.0", { now })
        val day = LocalDate.of(2026, 10, 29)
        fun missing() = j.cashNotCounted(day, day).let { it.sales to it.gross }
        fun upload() {
            j.signPending(device)
            j.record(j.toUpload(), JournalStatus("consistent"))
        }
        assertEquals(0L to 0L, missing())
        val a = j.cashSale(1_250)
        now += 60
        val b = j.cashSale(3_000)
        assertEquals(2L to 4_250L, missing())
        assertEquals(listOf(b.id, a.id), j.cashSales(day, day).map { it.id })
        assertEquals(Journal.CashSale(b.id, Money(3_000), java.time.Instant.ofEpochSecond(now)), j.cashSales(day, day)[0])
        upload()
        assertEquals(0L to 0L, missing()) // the platform counts them now
        j.undoCashSale(a.id)
        assertEquals(-1L to -1_250L, missing()) // and one too many
        assertEquals(listOf(b.id), j.cashSales(day, day).map { it.id })
        val c = j.cashSale(700)
        j.undoCashSale(c.id)
        j.undoCashSale(c.id)
        assertEquals(-1L to -1_250L, missing())
        upload()
        assertEquals(0L to 0L, missing())

        // Brasília's days: 23:59 is today's, a minute later is tomorrow's.
        now = java.time.Instant.parse("2026-10-30T02:59:59Z").epochSecond
        j.cashSale(100)
        now += 1
        j.cashSale(200)
        assertEquals(1L to 100L, missing())
        assertEquals(1L to 200L, j.cashNotCounted(day.plusDays(1), day.plusDays(1)).let { it.sales to it.gross })
        assertEquals(2L to 300L, j.cashNotCounted(day, day.plusDays(1)).let { it.sales to it.gross })
        assertEquals(3, j.cashSales(day, day.plusDays(1)).size)
        assertEquals(2L, j.cashNotCounted(LocalDate.MIN, LocalDate.MAX).sales) // of any day
    }

    /** The cashier is told that a sale could not be noted down, so it is nowhere: not in the day's total, nor in the chain. */
    @Test
    fun whatCannotBeWrittenDownDidNotHappen() {
        var full = false
        val j = Journal(object : JournalStore {
            override fun read(): String? = null
            override fun write(data: String) { if (full) throw java.io.IOException("No space left on device") }
        }, device.publicKeyHex, root.publicKeyHex, "0.1.0")
        val a = j.cashSale(500)
        full = true
        assertTrue(runCatching { j.cashSale(700) }.isFailure)
        assertTrue(runCatching { j.undoCashSale(a.id) }.isFailure)
        assertEquals(a.id, j.head)
        assertEquals(listOf(500L), j.cashSales(LocalDate.MIN, LocalDate.MAX).map { it.amount.centavos })
        full = false
        j.undoCashSale(a.id)
        assertEquals(2L, j.lastSeq)
        assertEquals(CashTotal(), j.cashNotCounted(LocalDate.MIN, LocalDate.MAX))
    }

    @Test(expected = IllegalArgumentException::class)
    fun onlyTheDeviceKeySigns() {
        val j = Journal(MemoryJournalStore(), device.publicKeyHex, root.publicKeyHex, "0.1.0")
        j.append("session_start")
        j.signPending(root)
    }

    @Test
    fun aCorruptStoreStartsAFreshJournal() {
        val store = MemoryJournalStore().apply { write("{not json") }
        val j = Journal(store, device.publicKeyHex, root.publicKeyHex, "0.1.0")
        assertNull(j.head)
        assertEquals(1L, Json.parseToJsonElement(j.append("session_start").content).jsonObject["seq"]!!.jsonPrimitive.long)
    }
}
