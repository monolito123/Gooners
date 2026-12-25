package br.com.gooners.pay.core.display

import kotlin.math.abs
import kotlin.math.max

/** A place on the screen, from its top left corner. */
data class Spot(val x: Float, val y: Float) {
    companion object {
        private const val SHAPE_TOLERANCE = 0.12f
        private const val LOWEST = 0.6f

        /**
         * Where the phone's NFC antenna is behind the screen while the phone is held upright, in the
         * screen's pixels (docs/05 §2.7). Android tells its place on the phone's body in millimetres
         * if the phone's maker filled it in. Android 14 counted y from the bottom ([fromBottom]);
         * later versions count it from the top.
         *
         * null when the numbers cannot be right or are not about this screen, as a fold's outer one:
         * a wrong place is worse than none. One in the lower part of the phone comes from a maker
         * that counts from the other end.
         */
        fun ofAntenna(bodyWidth: Int, bodyHeight: Int, x: Int, y: Int, fromBottom: Boolean, screenWidth: Int, screenHeight: Int): Spot? {
            if (x !in 1 until bodyWidth || y !in 1 until bodyHeight || screenWidth <= 0 || screenHeight <= 0) return null
            if (abs(bodyWidth.toFloat() / bodyHeight * screenHeight / screenWidth - 1) > SHAPE_TOLERANCE) return null
            val down = (if (fromBottom) bodyHeight - y else y).toFloat() / bodyHeight
            return if (down > LOWEST) null else Spot(x.toFloat() / bodyWidth * screenWidth, down * screenHeight)
        }
    }
}

/**
 * The screen while the customer holds the card: a circle over the antenna, the words below it, and
 * the amount above it where there is room, otherwise below too. All in one unit (dp).
 */
data class CardLayout(val x: Float, val y: Float, val amountAbove: Boolean) {
    companion object {
        /**
         * The layout for an area of [width] by [height] with the [antenna] at a place counted from
         * the area's corner; [radius] is the circle's, [amount] and [words] the heights they need.
         * null when the circle cannot be over the antenna: the area is too small, or is another
         * part of the screen (two apps side by side).
         */
        fun of(width: Float, height: Float, antenna: Spot, radius: Float, amount: Float, words: Float): CardLayout? {
            val y = max(antenna.y, radius) // an antenna by the cameras is partly behind the status bar
            if (y - antenna.y > radius || antenna.x < radius || antenna.x > width - radius) return null
            val above = y - radius >= amount
            return if (y + radius + words + (if (above) 0f else amount) > height) null else CardLayout(antenna.x, y, above)
        }
    }
}

/**
 * The four lights of a contactless reader as every terminal shows them (EMV Contactless Book A,
 * chapter 9): the first is on while the reader waits for a card. Once it has read one, all four come
 * on one after another, stay and go out, and the card can be taken away.
 */
object CardLights {
    const val COUNT = 4

    /** From the read until all of them are out again. */
    const val READ_MILLIS = 1_000L

    /** Until the last one is on. */
    const val RUN_MILLIS = 250L

    /** How many are on, [sinceRead] milliseconds after the card was read; null while the reader waits. */
    fun lit(sinceRead: Long?): Int = when {
        sinceRead == null -> 1
        sinceRead >= READ_MILLIS -> 0
        else -> (1 + sinceRead * COUNT / RUN_MILLIS).coerceAtMost(COUNT.toLong()).toInt()
    }
}
