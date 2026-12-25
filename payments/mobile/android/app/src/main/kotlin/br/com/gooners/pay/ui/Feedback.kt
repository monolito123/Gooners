package br.com.gooners.pay.ui

import android.content.Context
import android.media.AudioAttributes
import android.media.AudioFormat
import android.media.AudioManager
import android.media.AudioTrack
import android.provider.Settings.Global
import android.view.HapticFeedbackConstants
import android.view.View
import br.com.gooners.pay.core.display.Tone
import br.com.gooners.pay.data.Settings

/**
 * Sound and touch for the moments of a sale (docs/06 §7). Sounds follow the ring mode,
 * except the approval tone, which the merchant can force on for a busy counter.
 */
class Feedback(private val context: Context, private val settings: Settings) {
    private val tracks = mutableMapOf<Pair<Tone, Int>, AudioTrack>()

    /** "Remove animations" in the system settings: motion becomes cross-fades. */
    fun reduceMotion(): Boolean = Global.getFloat(context.contentResolver, Global.ANIMATOR_DURATION_SCALE, 1f) == 0f

    fun cardRead(view: View) {
        view.performHapticFeedback(HapticFeedbackConstants.CLOCK_TICK)
        play(Tone.CARD_READ)
    }

    fun approved(view: View) {
        view.performHapticFeedback(HapticFeedbackConstants.CONFIRM)
        play(Tone.APPROVED, always = settings.approvalTone)
    }

    fun declined(view: View) {
        view.performHapticFeedback(HapticFeedbackConstants.REJECT) // a double pulse
        play(Tone.DECLINED)
    }

    /** Another phone of the shop asks this one to take a card. */
    fun asked(view: View) {
        view.performHapticFeedback(HapticFeedbackConstants.LONG_PRESS)
        play(Tone.ASKED)
    }

    /** Sound is a courtesy: when the phone cannot play one, the screen and the haptic still say what happened. */
    private fun play(tone: Tone, always: Boolean = false) {
        val ringing = context.getSystemService(AudioManager::class.java)?.ringerMode == AudioManager.RINGER_MODE_NORMAL
        if (!ringing && !always) return
        // A phone on silent or vibrate mutes its notifications, not its media.
        val usage = if (ringing) AudioAttributes.USAGE_NOTIFICATION_EVENT else AudioAttributes.USAGE_MEDIA
        runCatching {
            tracks.values.forEach(AudioTrack::stop)
            tracks.getOrPut(tone to usage) { track(tone, usage) }.run {
                reloadStaticData()
                play()
            }
        }
    }

    private fun track(tone: Tone, usage: Int): AudioTrack {
        val pcm = tone.samples(RATE).map { (it * Short.MAX_VALUE).toInt().toShort() }.toShortArray()
        return AudioTrack.Builder()
            .setAudioAttributes(AudioAttributes.Builder().setUsage(usage).setContentType(AudioAttributes.CONTENT_TYPE_SONIFICATION).build())
            .setAudioFormat(AudioFormat.Builder().setEncoding(AudioFormat.ENCODING_PCM_16BIT).setSampleRate(RATE).setChannelMask(AudioFormat.CHANNEL_OUT_MONO).build())
            .setTransferMode(AudioTrack.MODE_STATIC)
            .setBufferSizeInBytes(pcm.size * Short.SIZE_BYTES)
            .build().apply { write(pcm, 0, pcm.size) }
    }

    private companion object {
        const val RATE = 44_100
    }
}
