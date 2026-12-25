package br.com.gooners.pay.core.auth

import br.com.gooners.pay.core.api.EnrolledDevice
import br.com.gooners.pay.core.base64
import br.com.gooners.pay.core.base64Url
import br.com.gooners.pay.core.nostr.Bech32
import br.com.gooners.pay.core.nostr.Event
import br.com.gooners.pay.core.nostr.NostrKeys
import br.com.gooners.pay.core.randomBytes
import br.com.gooners.pay.core.sha256
import br.com.gooners.pay.core.toHex
import kotlinx.serialization.Serializable
import kotlinx.serialization.json.Json
import kotlinx.serialization.json.buildJsonObject
import kotlinx.serialization.json.put
import kotlinx.serialization.json.putJsonObject

internal val json = Json { ignoreUnknownKeys = true; explicitNulls = false; encodeDefaults = true }

/**
 * NIP-98 (kind 27235): the device signs the exact URL, method and body of its login, and of each
 * request that somebody has to confirm on the phone (docs/02 §3.2). That one is tied to the
 * request's Idempotency-Key, so sending it again repeats nothing.
 */
object Nip98 {
    const val KIND = 27235

    fun event(keys: NostrKeys, method: String, url: String, body: ByteArray, createdAt: Long, aux: ByteArray? = null, idempotencyKey: String? = null): Event =
        Event(createdAt = createdAt, kind = KIND, content = "",
            tags = listOfNotNull(listOf("u", url), listOf("method", method), listOf("payload", sha256(body).toHex()), idempotencyKey?.let { listOf("idempotency-key", it) }))
            .signedBy(keys, aux)

    /** The value of the Authorization header, or of Step-Up: "Nostr " + base64(event JSON). */
    fun header(event: Event): String = "Nostr " + base64(json.encodeToString(Event.serializer(), event).toByteArray(Charsets.UTF_8))
}

/** A P-256 public key as a JSON Web Key. */
@Serializable
data class Jwk(val kty: String = "EC", val crv: String = "P-256", val x: String, val y: String) {
    /** RFC 7638 thumbprint: SHA-256 of the required members in lexicographic order. */
    fun thumbprint(): String = base64Url(sha256("""{"crv":"$crv","kty":"$kty","x":"$x","y":"$y"}"""))
}

/**
 * Signs with a P-256 key that should never leave secure hardware (Android Keystore /
 * StrongBox, Secure Enclave). [sign] returns the raw 64-byte r‖s signature of SHA-256(data).
 */
interface P256Signer {
    val publicJwk: Jwk
    fun sign(data: ByteArray): ByteArray
}

/** DPoP proofs (RFC 9449) that bind every request to the device's hardware key. */
object Dpop {
    fun proof(signer: P256Signer, method: String, url: String, accessToken: String?, now: Long, jti: String = base64Url(randomBytes(16))): String {
        val header = buildJsonObject {
            put("typ", "dpop+jwt")
            put("alg", "ES256")
            putJsonObject("jwk") {
                put("kty", signer.publicJwk.kty)
                put("crv", signer.publicJwk.crv)
                put("x", signer.publicJwk.x)
                put("y", signer.publicJwk.y)
            }
        }
        val claims = buildJsonObject {
            put("jti", jti)
            put("htm", method)
            put("htu", htu(url))
            put("iat", now)
            if (accessToken != null) put("ath", base64Url(sha256(accessToken)))
        }
        val input = base64Url(header.toString().toByteArray()) + "." + base64Url(claims.toString().toByteArray())
        return input + "." + base64Url(signer.sign(input.toByteArray(Charsets.US_ASCII)))
    }

    /** The URL a proof names: no query and no fragment (RFC 9449 §4.2). */
    fun htu(url: String): String = url.substringBefore('#').substringBefore('?')
}

/** Converts a DER ECDSA signature (what JCA returns) to the 64-byte r‖s form JWS uses. */
fun derToRaw(der: ByteArray): ByteArray {
    require(der.size >= 8 && der[0] == 0x30.toByte()) { "not a DER signature" }
    var i = 2
    if (der[1].toInt() and 0x80 != 0) i = 2 + (der[1].toInt() and 0x7f)
    fun int(): ByteArray {
        require(der[i] == 0x02.toByte())
        val len = der[i + 1].toInt() and 0xff
        val v = der.copyOfRange(i + 2, i + 2 + len)
        i += 2 + len
        val trimmed = v.dropWhile { it == 0.toByte() }.toByteArray()
        require(trimmed.size <= 32)
        return ByteArray(32 - trimmed.size) + trimmed
    }
    return int() + int()
}

/** Android key attestation (docs/05 §2.4). */
object KeyAttestation {
    /**
     * What the app passes to setAttestationChallenge when it generates its DPoP key: binds
     * the hardware-attested key to the device's Nostr key (conformance vector).
     */
    fun challenge(devicePubkeyHex: String): ByteArray = sha256("goonerspay/v1/key-attestation:$devicePubkeyHex")
}

/** The merchant root key's device authorization list (kind 17710, docs/03 §4.2). */
object DeviceList {
    const val KIND = 17710
    const val MAX = 20

    data class Entry(val pubkeyHex: String, val platform: String, val label: String)

    /** A phone the platform lists, as an entry of the next list. */
    fun entry(d: EnrolledDevice) = Entry(Bech32.decode("npub", d.deviceNpub).toHex(), d.platform, d.label.orEmpty())

    /** The first list a phone signs as the owner's: itself, then the phones the owner still has (docs/03 §4.4). */
    fun first(own: Entry, stay: List<Entry>): List<Entry> = (listOf(own) + stay.filter { it.pubkeyHex != own.pubkeyHex })
        .also { require(it.size <= MAX) { "Uma loja tem até $MAX aparelhos. Desmarque pelo menos um." } }

    fun event(root: NostrKeys, merchantId: String, devices: List<Entry>, createdAt: Long, aux: ByteArray? = null): Event {
        require(devices.size in 1..MAX) { "a device list holds 1 to $MAX devices" }
        val tags = mutableListOf(listOf("v", "1"), listOf("merchant", merchantId))
        devices.forEach { tags += listOf("device", it.pubkeyHex, it.platform, it.label.take(40), createdAt.toString()) }
        return Event(createdAt = createdAt, kind = KIND, tags = tags, content = "").signedBy(root, aux)
    }
}

/** The merchant's root key on a new phone: typed from the paper the owner wrote it on, or from a copy with a password (docs/03 §4.4). */
object WrittenRootKey {
    /** The key, once its checksum and the merchant's npub match; [password] opens a copy. The caller wipes it. */
    fun read(typed: String, rootNpub: String, password: String = ""): NostrKeys {
        val key = KeyCopy.find(typed)?.let { KeyCopy.open(it, password) } ?: runCatching { NostrKeys.fromNsec(typed.filterNot(Char::isWhitespace)) }.getOrNull()
        requireNotNull(key) { "A chave digitada não confere. Ela começa com nsec1: compare letra por letra com o papel." }
        if (key.npub != rootNpub) {
            key.wipe()
            throw IllegalArgumentException("Esta não é a chave desta loja. Confira se é o papel ou a cópia certa.")
        }
        return key
    }
}
