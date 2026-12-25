package br.com.gooners.pay.core.checkout

import br.com.gooners.pay.core.api.GoonersPayApi
import br.com.gooners.pay.core.wording.Wording
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.collectLatest

/**
 * What the app says while the platform does not answer, or while it has no session: what goes on
 * without them, and the way back (docs/05 §2.5).
 */
data class Connection(val words: String, val canConnect: Boolean) {
    companion object {
        /** Null while all is well. [pix]: this phone can make Pix codes itself. */
        fun of(session: Boolean, reached: Boolean, pix: Boolean): Connection? = when {
            session && reached -> null
            reached -> Connection(Wording.BACK_ONLINE, canConnect = true)
            else -> Connection(Wording.offline(pix), canConnect = !session)
        }
    }
}

/** While the platform does not answer, asks now and then whether it does again. */
suspend fun watchConnection(reached: StateFlow<Boolean>, everyMillis: Long = 15_000, api: () -> GoonersPayApi) {
    reached.collectLatest { up ->
        while (!up) {
            delay(everyMillis)
            api().reachable()
        }
    }
}
