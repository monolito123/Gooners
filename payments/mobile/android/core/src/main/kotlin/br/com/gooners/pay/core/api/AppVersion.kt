package br.com.gooners.pay.core.api

import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow

/**
 * What this phone runs, stated in every request, and what the platform answered about it:
 * operations can stop a version of the app, or of the card reader inside it (docs/05 §2.4).
 *
 * [running] is the app's build and then its reader's product ("android/142 acme-mpoc/2.3.1").
 */
class AppVersion(private val running: () -> String) {
    private val _mustUpdate = MutableStateFlow(false)
    private val _cardsOff = MutableStateFlow(false)

    /** This version was stopped: until the app is updated it may only finish the sale it is in. */
    val mustUpdate: StateFlow<Boolean> = _mustUpdate.asStateFlow()

    /** Card sales are off in this version; Pix and everything else go on. */
    val cardsOff: StateFlow<Boolean> = _cardsOff.asStateFlow()

    internal val header: String get() = running()

    /** Each login says anew what this version may not do. */
    internal fun loggedIn(session: Session) {
        _mustUpdate.value = false
        _cardsOff.value = NO_CARD in session.restrictions
    }

    internal fun refused(e: ApiException) {
        if (e.updateRequired) _mustUpdate.value = true
        if (e.cardsOff) _cardsOff.value = true
    }

    /** The cashier tries again: the platform's next answer decides. */
    fun askAgain() {
        _mustUpdate.value = false
    }

    companion object {
        const val HEADER = "GoonersPay-App"
        private const val NO_CARD = "no_card"
    }
}
