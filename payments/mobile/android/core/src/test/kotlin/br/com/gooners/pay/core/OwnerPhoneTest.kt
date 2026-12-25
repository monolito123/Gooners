package br.com.gooners.pay.core

import br.com.gooners.pay.core.auth.DeviceList
import br.com.gooners.pay.core.auth.WrittenRootKey
import br.com.gooners.pay.core.nostr.NostrKeys
import org.junit.Assert.assertEquals
import org.junit.Assert.assertThrows
import org.junit.Assert.assertTrue
import org.junit.Test

/** The owner's new phone: the written root key, and the phones that stay (docs/03 §4.4). */
class OwnerPhoneTest {
    @Test fun aMistypedKeyIsRefusedBeforeItSignsAnything() {
        val root = NostrKeys.generate()
        val nsec = root.nsec()
        assertEquals(root.publicKeyHex, WrittenRootKey.read("  ${nsec.uppercase()}\n", root.npub).publicKeyHex)
        val last = if (nsec.last() == 'q') 'p' else 'q'
        for (bad in listOf("", "nsec1", nsec.dropLast(1) + last, nsec.dropLast(1), root.npub)) {
            val e = assertThrows(bad, IllegalArgumentException::class.java) { WrittenRootKey.read(bad, root.npub) }
            assertTrue(e.message!!.startsWith("A chave digitada não confere."))
        }
        val other = assertThrows(IllegalArgumentException::class.java) { WrittenRootKey.read(NostrKeys.generate().nsec(), root.npub) }
        assertTrue(other.message!!.startsWith("Esta não é a chave desta loja."))
    }

    @Test fun theFirstListIsThisPhoneAndTheOnesThatStay() {
        fun e(i: Int) = DeviceList.Entry(i.toString(16).padStart(64, '0'), "android", "$i")
        assertEquals(listOf(e(1), e(2)), DeviceList.first(e(1), listOf(e(2), e(1))))
        assertEquals(20, DeviceList.first(e(0), (1..19).map(::e)).size)
        val full = assertThrows(IllegalArgumentException::class.java) { DeviceList.first(e(0), (1..20).map(::e)) }
        assertTrue(full.message!!.contains("20 aparelhos"))
    }
}
