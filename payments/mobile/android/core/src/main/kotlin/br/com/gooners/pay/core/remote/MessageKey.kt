package br.com.gooners.pay.core.remote

import br.com.gooners.pay.core.hexToBytes
import br.com.gooners.pay.core.nostr.NostrKeys
import br.com.gooners.pay.core.randomBytes
import br.com.gooners.pay.core.sha256
import br.com.gooners.pay.core.toHex
import fr.acinq.secp256k1.Secp256k1
import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable
import java.time.Instant
import java.time.LocalDateTime
import java.time.ZoneOffset
import java.time.format.DateTimeFormatter
import java.time.format.DateTimeParseException

/**
 * What a running app signs and reads the messages of the shop's other phones with (docs/03 §4.6). The
 * phone's device key, which a finger unlocks at login, says whose it is, for a day at most: another
 * phone checks that by itself, against the shop's device keys, without asking the platform.
 */
@Serializable
data class MessageKey(val pubkey: String, @SerialName("expires_at") val expiresAt: String, val sig: String) {
    /** Whether the device key [device] vouches for this one now. */
    fun vouchedBy(device: String, now: Long): Boolean {
        val until = try {
            LocalDateTime.parse(expiresAt, TIME).toEpochSecond(ZoneOffset.UTC)
        } catch (_: DateTimeParseException) {
            return false
        }
        if (now >= until || until > now + LIFE + SKEW) return false // both phones' clocks may be off, each its own way
        if (!HEX32.matches(pubkey) || !HEX32.matches(device) || !HEX64.matches(sig)) return false
        return runCatching { Secp256k1.verifySchnorr(sig.hexToBytes(), digest(device, pubkey, expiresAt), device.hexToBytes()) }.getOrDefault(false)
    }

    companion object {
        /** How long a device key vouches for a message key: a day's work. */
        const val LIFE = 24 * 3600L
        /** How far apart two phones' clocks may be: the platform refuses the login of one a minute off its own. */
        internal const val SKEW = 120L
        private val TIME = DateTimeFormatter.ofPattern("uuuu-MM-dd'T'HH:mm:ss'Z'").withResolverStyle(java.time.format.ResolverStyle.STRICT)
        private val HEX32 = Regex("[0-9a-f]{64}")
        private val HEX64 = Regex("[0-9a-f]{128}")

        // No event's ID can be taken for it: that is the hash of a JSON array.
        private fun digest(device: String, pubkey: String, expiresAt: String) = sha256("goonerspay/v1/message-key:$device:$pubkey:$expiresAt")

        /** [device] vouches for [pubkey] until [until]; [aux] is fixed only in tests. */
        fun sign(device: NostrKeys, pubkey: String, until: Long, aux: ByteArray? = null): MessageKey {
            val expiresAt = TIME.format(Instant.ofEpochSecond(until).atOffset(ZoneOffset.UTC))
            return MessageKey(pubkey, expiresAt, device.signSchnorr(digest(device.publicKeyHex, pubkey, expiresAt), aux ?: randomBytes(32)).toHex())
        }
    }
}

/**
 * This app among the shop's phones: a message key made when it starts, kept in memory and never written
 * down, and the word of the phone's device key for it, renewed at each login.
 */
class MessageIdentity(val keys: NostrKeys = NostrKeys.generate()) {
    class Vouched(val device: String, val key: MessageKey)

    /** Null until the phone has logged in. */
    @Volatile
    var vouched: Vouched? = null
        private set

    /** What the login sends, while the device key is unlocked. */
    fun vouch(device: NostrKeys, now: Long): Vouched = Vouched(device.publicKeyHex, MessageKey.sign(device, keys.publicKeyHex, now + MessageKey.LIFE))

    /** The platform took it: the shop's other phones see it from now on. */
    fun accepted(v: Vouched) {
        vouched = v
    }

    /** The phone left the shop. */
    fun forget() {
        vouched = null
    }
}
