package br.com.gooners.pay.security

import android.content.Context
import br.com.gooners.pay.core.api.IntegrityTokens
import com.google.android.gms.tasks.Task
import com.google.android.play.core.integrity.IntegrityManagerFactory
import com.google.android.play.core.integrity.StandardIntegrityException
import com.google.android.play.core.integrity.StandardIntegrityManager.PrepareIntegrityTokenRequest
import com.google.android.play.core.integrity.StandardIntegrityManager.StandardIntegrityTokenProvider
import com.google.android.play.core.integrity.StandardIntegrityManager.StandardIntegrityTokenRequest
import com.google.android.play.core.integrity.model.StandardIntegrityErrorCode
import kotlinx.coroutines.suspendCancellableCoroutine
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock
import kotlin.coroutines.cancellation.CancellationException
import kotlin.coroutines.resume
import kotlin.coroutines.resumeWithException

/**
 * Play Integrity standard requests (docs/05 §2.4). The token provider is prepared at login, so
 * the first sale does not wait for it, and prepared again when Play says it went stale. Each
 * card sale asks for a token over its own body's hash (GoonersPayApi.Authed.authorize); the
 * platform has Google decode it and checks the app, the phone and the hash.
 */
class PlayIntegrityTokens(context: Context, private val cloudProjectNumber: Long) : IntegrityTokens {
    private val manager = IntegrityManagerFactory.createStandard(context.applicationContext)
    private val mutex = Mutex()
    private var provider: StandardIntegrityTokenProvider? = null

    /** Prepares the provider once; later calls return the one prepared. */
    suspend fun prepare(): StandardIntegrityTokenProvider = mutex.withLock {
        provider ?: manager.prepareIntegrityToken(
            PrepareIntegrityTokenRequest.builder().setCloudProjectNumber(cloudProjectNumber).build(),
        ).await().also { provider = it }
    }

    override suspend fun token(requestHash: String): String? {
        repeat(2) { attempt ->
            try {
                return prepare().request(StandardIntegrityTokenRequest.builder().setRequestHash(requestHash).build()).await().token()
            } catch (e: CancellationException) {
                throw e
            } catch (e: StandardIntegrityException) {
                // A stale provider: prepare a new one and ask once more. Any other refusal
                // (no Play Store, too many requests) sends the sale without a token.
                if (e.errorCode != StandardIntegrityErrorCode.INTEGRITY_TOKEN_PROVIDER_INVALID || attempt > 0) return null
                mutex.withLock { provider = null }
            } catch (e: Exception) {
                return null // no Play services, no network: the platform decides
            }
        }
        return null
    }
}

/** Awaits a Play services task, without the coroutines-play-services library. */
private suspend fun <T> Task<T>.await(): T = suspendCancellableCoroutine { cont ->
    addOnCompleteListener { t ->
        when {
            t.isSuccessful -> cont.resume(t.result)
            t.isCanceled -> cont.cancel()
            else -> cont.resumeWithException(t.exception ?: IllegalStateException("Play Integrity task failed"))
        }
    }
}
