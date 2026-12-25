package br.com.gooners.pay

import android.app.Application
import android.content.Context
import br.com.gooners.pay.core.api.AppVersion
import br.com.gooners.pay.core.api.GoonersPayApi
import br.com.gooners.pay.core.hexToBytes
import br.com.gooners.pay.core.mpoc.EmulatedMpoc
import br.com.gooners.pay.core.mpoc.MpocCardReader
import br.com.gooners.pay.core.records.Records
import br.com.gooners.pay.core.remote.MessageIdentity
import br.com.gooners.pay.core.remote.RelayLine
import br.com.gooners.pay.core.sandbox.CardReadException
import br.com.gooners.pay.core.sandbox.CardReader
import br.com.gooners.pay.core.sandbox.SandboxCardReader
import br.com.gooners.pay.core.sandbox.TestCardChoice
import br.com.gooners.pay.data.FileJournalStore
import br.com.gooners.pay.data.FileRecordStore
import br.com.gooners.pay.data.Settings
import br.com.gooners.pay.reader.MpocSdkProvider
import br.com.gooners.pay.security.AndroidPosture
import br.com.gooners.pay.security.IntegrityProvider
import br.com.gooners.pay.security.KeyAttestationIntegrity
import br.com.gooners.pay.security.KeyVault
import br.com.gooners.pay.security.PlayIntegrityTokens
import br.com.gooners.pay.security.TerminalCertificates
import br.com.gooners.pay.security.Unlocker
import kotlinx.coroutines.flow.MutableStateFlow
import java.io.File

class GoonersPayApp : Application() {
    val container by lazy { AppContainer(this) }
}

/** The app's long-lived objects. */
class AppContainer(context: Context) {
    val settings = Settings(context)
    val journalStore = FileJournalStore(File(context.filesDir, "journal.json"))
    /** The last days' sales and statements, to read without a connection (docs/03 §7.2). */
    val records = Records(FileRecordStore(File(context.filesDir, "records")))
    val vault = KeyVault(context)
    val unlocker = Unlocker()
    val integrity: IntegrityProvider by lazy { KeyAttestationIntegrity(vault) }
    /** Play Integrity tokens with each card sale, in builds Play distributes (docs/05 §2.4). */
    val playIntegrity: PlayIntegrityTokens? by lazy {
        BuildConfig.PLAY_CLOUD_PROJECT.takeIf { it > 0 }?.let { PlayIntegrityTokens(context, it) }
    }
    val posture = AndroidPosture(context)
    /** The terminal's mutual-TLS key and certificate (docs/05 §2.4). */
    val terminalCertificates by lazy { TerminalCertificates(context) }
    val feedback = br.com.gooners.pay.ui.Feedback(context, settings)

    /** The key other phones of the shop write to: a new one each time the app starts, vouched for at each login (docs/03 §4.6). */
    val me = MessageIdentity()
    /** Their relays, while the app is on screen. */
    val line = RelayLine(me.keys)

    /** What this phone runs, for the platform's kill switch (docs/05 §2.4). */
    val version = AppVersion {
        listOfNotNull("android/${BuildConfig.VERSION_CODE}", runCatching { reader() }.getOrNull()?.product).joinToString(" ")
    }

    /** Whether the platform answered the last request (docs/05 §2.5). */
    val reached = MutableStateFlow(true)

    fun api(url: String = settings.apiUrl): GoonersPayApi {
        val pins = BuildConfig.API_PINS.split(',').map { it.trim() }.filter { it.startsWith("sha256/") }
        val host = runCatching { java.net.URI(url).host }.getOrNull()
        if (pins.isNotEmpty() && host == BuildConfig.PINNED_HOST) return GoonersPayApi(url, GoonersPayApi.defaultClient(host, pins), version = version, reached = reached)
        return GoonersPayApi(url, version = version, reached = reached)
    }

    /**
     * The card reader: a licensed MPoC SDK when this build carries one (docs/05 §2.2, see
     * MpocSdkProvider). Otherwise, in the sandbox only, a test reader chosen by the sandbox card
     * key the phone was paired with: the development key (64 hex digits) gives the
     * development-format reader, the sandbox's BDK (32 hex digits) an emulated MPoC SDK that
     * sends TDES DUKPT, as certified readers do.
     */
    @Synchronized
    fun reader(): CardReader {
        mpoc?.let { return it }
        val key = settings.sandboxCardKey
        testReader?.takeIf { testKey == key }?.let { return it.first }
        val made: Pair<CardReader, TestCardChoice> = when {
            !isSandboxCardKey(key) -> throw CardReadException("Nenhum leitor de cartão disponível neste aparelho. Use Pix.")
            key.length == 64 -> SandboxCardReader(key.hexToBytes(), tapAfterMillis = TEST_TAP_MILLIS).let { it to it }
            else -> EmulatedMpoc(key.hexToBytes(), tapAfterMillis = TEST_TAP_MILLIS).let { MpocCardReader(it) to it }
        }
        testReader = made
        testKey = key
        return made.first
    }

    /** The licensed MPoC SDK's reader, when this build carries one and it runs on this phone. */
    private val mpoc: CardReader? by lazy { MpocSdkProvider.load(context)?.let(::MpocCardReader) }

    private var testReader: Pair<CardReader, TestCardChoice>? = null
    private var testKey = ""

    /** The sandbox's test reader, to choose which test card it taps. */
    fun testCardsOrNull(): TestCardChoice? = runCatching { reader() }.getOrNull()?.let { r -> testReader?.takeIf { it.first === r }?.second }

    companion object {
        /** A test reader's customer takes a moment, as a real one does: the waiting screen can be seen. */
        private const val TEST_TAP_MILLIS = 1_500L

        /** A sandbox card key: the development key (64 hex digits) or the sandbox's BDK (32). */
        fun isSandboxCardKey(key: String): Boolean = (key.length == 64 || key.length == 32) && key.all { it in '0'..'9' || it in 'a'..'f' }
    }
}
