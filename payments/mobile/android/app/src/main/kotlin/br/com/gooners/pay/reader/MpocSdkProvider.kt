package br.com.gooners.pay.reader

import android.content.Context
import br.com.gooners.pay.core.mpoc.MpocSdk
import java.util.ServiceLoader

/**
 * Where a licensed MPoC SDK plugs in (docs/05 §2.2). The provider's SDK lives in its own Gradle
 * module, added only to the builds that carry it. The module implements this interface and names
 * its class in META-INF/services/br.com.gooners.pay.reader.MpocSdkProvider; the app then reads
 * cards through it, and feature code sees only MpocCardReader. No such module exists yet: it
 * comes with the MPoC provider's contract and SDK.
 */
interface MpocSdkProvider {
    /** The SDK, or null when it cannot read cards on this phone (no NFC, failed attestation, not enrolled). */
    fun create(context: Context): MpocSdk?

    companion object {
        /** The first SDK this build carries that runs on this phone; null when none does. */
        fun load(context: Context): MpocSdk? = runCatching {
            ServiceLoader.load(MpocSdkProvider::class.java, MpocSdkProvider::class.java.classLoader).firstNotNullOfOrNull { it.create(context) }
        }.getOrNull()
    }
}
