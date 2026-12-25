package br.com.gooners.pay.core.auth

import br.com.gooners.pay.core.nostr.Nip49
import br.com.gooners.pay.core.nostr.NostrKeys
import br.com.gooners.pay.core.wording.Wording

/**
 * The shop's root key under a password of the owner's (NIP-49): unlike the paper, it can be kept where
 * somebody else may come across it (docs/03 §4.1).
 */
object KeyCopy {
    const val SHORTEST = 12
    private const val START = Nip49.HRP + "1"
    /** A copy's length: 91 bytes in letters of 5 bits, and a checksum of 6. */
    private const val LETTERS = START.length + 146 + 6

    /** The password as it counts, without the spaces a keyboard leaves at its ends. One that is easy to guess, or mistyped, is refused in words. */
    fun password(typed: String, again: String): String {
        val password = typed.trim()
        val letters = password.codePoints().toArray()
        require(letters.size >= SHORTEST && letters.toSet().size >= SHORTEST / 2 && !letters.all { it in '0'.code..'9'.code }) { Wording.WEAK_PASSWORD }
        require(password == again.trim()) { Wording.PASSWORDS_DIFFER }
        return password
    }

    /** Takes a second or two, and 64 MiB. */
    fun make(root: NostrKeys, password: String): String = heavy { Nip49.encrypt(root, password) }

    /** The copy in a text that was typed, pasted or read by the camera; null when there is none in it. */
    fun find(text: String): String? {
        val letters = text.filterNot(Char::isWhitespace).lowercase()
        val at = letters.indexOf(START)
        return if (at < 0) null else letters.substring(at).take(LETTERS)
    }

    /** The key in a copy, this app's or another's. The caller wipes it. */
    fun open(copy: String, password: String): NostrKeys = heavy {
        try {
            try {
                Nip49.decrypt(copy, password.trim())
            } catch (e: Nip49.WrongPassword) {
                if (password == password.trim()) throw e
                Nip49.decrypt(copy, password) // another app may have kept the space
            }
        } catch (_: Nip49.WrongPassword) {
            throw IllegalArgumentException(Wording.WRONG_PASSWORD)
        } catch (_: IllegalArgumentException) {
            throw IllegalArgumentException(Wording.BROKEN_COPY)
        }
    }

    private fun <T> heavy(work: () -> T): T = try {
        work()
    } catch (_: OutOfMemoryError) {
        throw IllegalStateException("Falta memória livre neste celular. Nada foi feito. Feche outros apps e tente de novo.")
    }
}
