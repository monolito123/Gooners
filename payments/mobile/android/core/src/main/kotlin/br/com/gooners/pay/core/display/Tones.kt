package br.com.gooners.pay.core.display

import kotlin.math.PI
import kotlin.math.max
import kotlin.math.min
import kotlin.math.sin

/**
 * The sounds of a sale (docs/06 §7), synthesized so the app ships no audio files, and the same on
 * both phones: every terminal's success tone when the card was read (EMV Contactless Book A,
 * chapter 9: 1500 Hz for half a second), two rising notes on approval, one low note on a decline, and
 * one note twice, as a knock, when another phone of the shop asks this one to take a card.
 */
enum class Tone {
    CARD_READ, APPROVED, DECLINED, ASKED;

    /** Mono samples in −1…1 at [rate] a second. */
    fun samples(rate: Int): FloatArray = when (this) {
        CARD_READ -> note(1_500.0, 0.5, rate, 0.3)
        APPROVED -> note(1_046.5, 0.12, rate) + FloatArray((0.03 * rate).toInt()) + note(1_568.0, 0.16, rate) // C6 then G6
        DECLINED -> note(220.0, 0.35, rate) // A3
        ASKED -> note(659.3, 0.12, rate).let { it + FloatArray((0.08 * rate).toInt()) + it } // E5 twice
    }

    private companion object {
        /** A sine with a 5 ms attack and a 40 ms release, so it starts and ends without a click. */
        fun note(frequency: Double, seconds: Double, rate: Int, gain: Double = 0.5): FloatArray {
            val n = (seconds * rate).toInt()
            val attack = max(1, (0.005 * rate).toInt())
            val release = max(1, (0.04 * rate).toInt())
            return FloatArray(n) { i ->
                val envelope = min(1.0, min(i.toDouble() / attack, (n - 1 - i).toDouble() / release))
                (sin(2 * PI * frequency * i / rate) * envelope * gain).toFloat()
            }
        }
    }
}
