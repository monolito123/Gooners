package br.com.gooners.pay.core

import br.com.gooners.pay.core.auth.KeyCopy
import br.com.gooners.pay.core.auth.WrittenRootKey
import br.com.gooners.pay.core.nostr.Bech32
import br.com.gooners.pay.core.nostr.Nip49
import br.com.gooners.pay.core.nostr.NostrKeys
import br.com.gooners.pay.core.nostr.Scrypt
import br.com.gooners.pay.core.wording.Wording
import kotlinx.serialization.json.Json
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.jsonArray
import kotlinx.serialization.json.jsonObject
import kotlinx.serialization.json.jsonPrimitive
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNotEquals
import org.junit.Assert.assertNull
import org.junit.Assert.assertThrows
import org.junit.Test
import java.io.File

/** The shop's key under a password (NIP-49), against the text's own example and copies nostr-tools made. */
class KeyCopyTest {
    private val v: JsonObject = Json.parseToJsonElement(File(File(System.getProperty("conformance.vectors")).parentFile, "ncryptsec.json").readText()).jsonObject
    private val secret = v.text("secret")
    private val cases = v["cases"]!!.jsonArray.map { it.jsonObject }
    private fun JsonObject.text(name: String) = getValue(name).jsonPrimitive.content

    private fun refused(words: String, f: () -> Unit) = assertEquals(words, assertThrows(words, IllegalArgumentException::class.java) { f() }.message)

    @Test fun itOpensWhatOthersWrote() {
        assertEquals(4, cases.size)
        for (c in cases) assertEquals(c.text("about"), secret, Nip49.decrypt(c.text("ncryptsec"), c.text("password")).exportSecret().toHex())
    }

    /** With the salt and the nonce of a copy nostr-tools made, this app writes the same one. */
    @Test fun itWritesWhatOthersOpen() {
        val theirs = cases.last()
        val raw = Bech32.decode(Nip49.HRP, theirs.text("ncryptsec"))
        val keys = NostrKeys(secret.hexToBytes())
        assertEquals(theirs.text("ncryptsec"), Nip49.encrypt(keys, theirs.text("password"), raw[1].toInt(), raw.copyOfRange(2, 18), raw.copyOfRange(18, 42)))
        val (one, other) = List(2) { Bech32.decode(Nip49.HRP, Nip49.encrypt(keys, "nostr", logN = 1)) }
        assertNotEquals(one.copyOfRange(2, 18).toHex(), other.copyOfRange(2, 18).toHex())
        assertNotEquals(one.copyOfRange(18, 42).toHex(), other.copyOfRange(18, 42).toHex())
    }

    /** scrypt's own examples (RFC 7914 §12), so that a fault in it cannot hide behind the cipher's. */
    @Test fun scryptIsTheStandards() {
        assertEquals("fdbabe1c9d3472007856e7190d01e9fe7c6ad7cbc8237830e77376634b3731622eaf30d92e22a3886ff109279d9830dac727afb94a83ee6d8360cbdfa2cc0640",
            Scrypt.key("password".toByteArray(), "NaCl".toByteArray(), logN = 10, r = 8, p = 16, size = 64).toHex())
        assertEquals("7023bdcb3afd7348461c06cd81fd38ebfda8fbba904f8e3ea9b543f6545da1f2d5432955613f0fcf62d49705242a9af9e61e85dc0d651e40dfcf017b45575887",
            Scrypt.key("pleaseletmein".toByteArray(), "SodiumChloride".toByteArray(), logN = 14, r = 8, p = 1, size = 64).toHex())
    }

    /** Whoever finds a copy guesses at leisure, so each guess has to cost them 64 MiB. */
    @Test fun aCopyIsHardToGuess() {
        val keys = NostrKeys(secret.hexToBytes())
        val raw = Bech32.decode(Nip49.HRP, KeyCopy.make(keys, "quatro palavras bem soltas"))
        assertEquals(listOf<Byte>(2, 16), raw.take(2))
        assertEquals("the app does not know whether the key was ever kept openly", 2.toByte(), raw[42])
    }

    @Test fun whatIsNoCopyIsRefused() {
        val copy = cases.last()
        val raw = Bech32.decode(Nip49.HRP, copy.text("ncryptsec"))
        fun with(i: Int, b: Int) = Bech32.encode(Nip49.HRP, raw.copyOf().also { it[i] = b.toByte() })
        assertThrows(Nip49.WrongPassword::class.java) { Nip49.decrypt(copy.text("ncryptsec"), "outra") }
        assertThrows("what vouches for the key's past is covered", Nip49.WrongPassword::class.java) { Nip49.decrypt(with(42, 1), copy.text("password")) }
        assertThrows(Nip49.WrongPassword::class.java) { Nip49.decrypt(with(90, raw[90] + 1), copy.text("password")) }
        for (bad in listOf(with(0, 1), with(1, 0), with(1, 19), with(1, 255), Bech32.encode(Nip49.HRP, raw.copyOf(90)), Bech32.encode("nsec", raw), "")) {
            val e = assertThrows(bad, IllegalArgumentException::class.java) { Nip49.decrypt(bad, copy.text("password")) }
            assertEquals(bad, false, e is Nip49.WrongPassword)
        }
    }

    @Test fun aPasswordThatIsEasyToGuessIsRefused() {
        for (weak in listOf("", "padaria", "onze letras", "abababababababab", "111111111111", "27122026270819", "12.345.678/9".take(11), "👍👍👍👍👍👍👍👍👍👍👍👍")) {
            refused(Wording.WEAK_PASSWORD) { KeyCopy.password(weak, weak) }
        }
        refused(Wording.PASSWORDS_DIFFER) { KeyCopy.password("doze letras a", "doze letras b") }
        assertEquals("doze letrinha", KeyCopy.password(" doze letrinha ", "doze letrinha"))
        assertEquals("Rua Augusta 9", KeyCopy.password("Rua Augusta 9", "Rua Augusta 9\n"))
    }

    /** It comes back out of an e-mail, a cloud drive or a camera. */
    @Test fun aCopyIsFoundInWhatWasPasted() {
        val copy = cases[1].text("ncryptsec")
        for (text in listOf(copy, copy.uppercase(), Wording.keyCopy("Café Aurora", copy), "$copy\nEnviado do meu celular", copy.chunked(76).joinToString("\r\n"), "> ${copy.take(80)}\n${copy.drop(80)}  ")) {
            assertEquals(text, copy, KeyCopy.find(text))
        }
        for (text in listOf("", "nsec1", NostrKeys.generate().nsec(), "ncryptsec")) assertNull(text, KeyCopy.find(text))
        // Whoever finds it reads what it is, also when this phone no longer knows the shop's name.
        assertEquals("Cópia da chave da loja Café Aurora, do app goonersPAY", Wording.keyCopy("Café Aurora", copy).substringBefore('.'))
        assertEquals("Cópia da chave da loja, do app goonersPAY", Wording.keyCopy("", copy).substringBefore('.'))
    }

    @Test fun aNewPhoneTakesTheCopy() {
        val root = NostrKeys.generate()
        val copy = KeyCopy.make(root, "quatro palavras bem soltas")
        assertEquals(root.publicKeyHex, WrittenRootKey.read(Wording.keyCopy("Café Aurora", copy), root.npub, " quatro palavras bem soltas ").publicKeyHex)
        refused(Wording.WRONG_PASSWORD) { WrittenRootKey.read(copy, root.npub, "Quatro palavras bem soltas") }
        refused("Esta não é a chave desta loja. Confira se é o papel ou a cópia certa.") { WrittenRootKey.read(copy, NostrKeys.generate().npub, "quatro palavras bem soltas") }
        for (broken in listOf(copy.dropLast(1), copy.dropLast(1) + if (copy.last() == 'q') 'p' else 'q', "ncryptsec1")) {
            refused(Wording.BROKEN_COPY) { WrittenRootKey.read(broken, root.npub, "quatro palavras bem soltas") }
        }
        val spaced = Nip49.encrypt(root, "de outro app ", logN = 2)
        assertEquals(root.publicKeyHex, KeyCopy.open(spaced, "de outro app ").publicKeyHex)
        refused(Wording.WRONG_PASSWORD) { KeyCopy.open(spaced, "de outro app") }
    }
}
