package br.com.gooners.pay.core.links

import br.com.gooners.pay.core.api.ApiException
import br.com.gooners.pay.core.api.Clock
import br.com.gooners.pay.core.api.GoonersPayApi
import br.com.gooners.pay.core.api.LinkCreate
import br.com.gooners.pay.core.api.PaymentLink
import br.com.gooners.pay.core.api.ProfileContent
import br.com.gooners.pay.core.api.PublicProfile
import br.com.gooners.pay.core.api.SystemClock
import br.com.gooners.pay.core.nostr.Event
import br.com.gooners.pay.core.nostr.NostrKeys
import br.com.gooners.pay.core.wording.Wording
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Job
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.update
import kotlinx.coroutines.launch
import java.io.IOException
import java.time.Instant
import java.time.OffsetDateTime

/**
 * The shop's payment links, and what it shows of itself to everybody (docs/05 §2.10). The phone that
 * makes a link signs it, once the platform's answer says what was typed. Whether that arrives changes
 * nothing for the customer: a link works without it.
 */
class ShopLinks(private val scope: CoroutineScope, private val everyMillis: Long = 4_000, private val clock: Clock = SystemClock) {
    data class State(
        /** The shop's links, the newest first; null until the platform has said which there are. */
        val links: List<PaymentLink>? = null,
        /** Where the older ones begin, when there are any. */
        val next: String? = null,
        /** The link on the screen. */
        val shown: PaymentLink? = null,
        /** What the shop shows of itself, once it is known. */
        val profile: PublicProfile? = null,
    )

    private val _state = MutableStateFlow(State())
    val state: StateFlow<State> = _state.asStateFlow()
    @Volatile private var watching: Job? = null
    @Volatile private var handing: Job? = null

    suspend fun refresh(a: GoonersPayApi.Authed) {
        val page = a.paymentLinks()
        _state.update { it.copy(links = page.data, next = page.next) }
    }

    /** The links before those on the screen. */
    suspend fun more(a: GoonersPayApi.Authed) {
        val from = _state.value.next ?: return
        val page = a.paymentLinks(from)
        _state.update { s ->
            if (s.next != from) return@update s // two taps, one page
            s.copy(links = s.links.orEmpty() + page.data, next = page.next)
        }
    }

    /**
     * Makes a link and puts it on the screen. [key] is the phone's own, taken first: who does not
     * unlock it makes no link. It signs only what the platform's answer has as it was typed.
     */
    suspend fun create(a: GoonersPayApi.Authed, typed: LinkCreate, root: String, key: suspend () -> NostrKeys) {
        val k = key()
        val (made, signed) = try {
            val l = a.createLink(typed)
            l to if (l.says(typed)) PublicEvents.link(l, root, clock.now()).signedBy(k) else null
        } finally {
            k.wipe()
        }
        _state.update { it.copy(links = listOf(made) + it.links.orEmpty().filter { l -> l.id != made.id }) }
        show(a, made)
        if (signed != null) hand(a, made.id, signed)
    }

    /** Hands in a signature until the platform has answered. It takes none that is older than ten minutes. */
    private fun hand(a: GoonersPayApi.Authed, id: String, signed: Event) {
        handing?.cancel()
        handing = scope.launch {
            var wait = everyMillis
            while (a.live && clock.now() - signed.createdAt < SIGNED_SECONDS) { // never asks for a finger
                try {
                    a.signLink(id, signed)
                    return@launch
                } catch (e: ApiException) {
                    if (e.refusal) return@launch // it was paid or closed meanwhile
                } catch (_: IOException) {
                }
                delay(wait)
                wait *= 2
            }
        }
    }

    /** Puts a link on the screen, and follows it there while it can be paid. */
    fun show(a: GoonersPayApi.Authed, l: PaymentLink) {
        _state.update { it.copy(shown = l) }
        watching?.cancel()
        watching = scope.launch {
            var wait = everyMillis
            while (_state.value.shown?.let { it.id == l.id && it.open } == true) {
                delay(wait)
                if (a.live) runCatching { a.paymentLink(l.id) }.onSuccess(::seen)
                wait = minOf(wait * 5 / 4, everyMillis * 8)
            }
        }
    }

    fun hide() {
        watching?.cancel()
        _state.update { it.copy(shown = null) }
    }

    /** Ends the link on the screen. Refused because the customer had just paid, the link says so. */
    suspend fun close(a: GoonersPayApi.Authed) {
        val l = _state.value.shown ?: return
        try {
            seen(a.closeLink(l.id))
        } catch (e: ApiException) {
            if (e.status == 409) runCatching { a.paymentLink(l.id) }.onSuccess(::seen)
            throw e
        }
    }

    private fun seen(l: PaymentLink) = _state.update { s ->
        s.copy(links = s.links?.map { if (it.id == l.id) l else it }, shown = if (s.shown?.id == l.id) l else s.shown)
    }

    // ---- what the shop shows of itself, on the owner's phone ----

    suspend fun loadProfile(a: GoonersPayApi.Authed) = profile(a.publicProfile())

    /** The addresses of new links begin with [name] from now on; those there are go on working. */
    suspend fun rename(a: GoonersPayApi.Authed, name: String) = profile(a.choosePublicName(name.trim()))

    /**
     * Publishes [p], which the owner has read, signed with the root key. [platformKeys] are the keys
     * this app takes receipts from: the owner cannot tell one from another, so the app does.
     */
    suspend fun publish(a: GoonersPayApi.Authed, p: ProfileContent, platformKeys: Set<String> = emptySet(), root: suspend () -> NostrKeys) {
        check(p.v == 1 && (platformKeys.isEmpty() || p.receipts.signer in platformKeys)) { Wording.PROFILE_UNKNOWN }
        val k = root()
        val signed = try {
            PublicEvents.profile(p, clock.now()).signedBy(k)
        } finally {
            k.wipe()
        }
        profile(a.publishProfile(signed))
    }

    suspend fun withdraw(a: GoonersPayApi.Authed) {
        a.withdrawProfile()
        loadProfile(a)
    }

    private fun profile(p: PublicProfile) = _state.update { it.copy(profile = p) }

    /** The phone's keys are gone, and with them whose links these were. */
    fun forget() {
        watching?.cancel()
        handing?.cancel()
        _state.value = State()
    }

    companion object {
        /** How long the platform takes a signature after it was made. */
        const val SIGNED_SECONDS = 600L

        /** Whether the platform made what was asked of it: the phone signs nothing else. */
        internal fun PaymentLink.says(typed: LinkCreate): Boolean = title == typed.title && amount == typed.amount && currency == "BRL" && singleUse == typed.singleUse &&
            (typed.expiresAt == null || expiresAt?.let(Instant::parse) == OffsetDateTime.parse(typed.expiresAt).toInstant())
    }
}
