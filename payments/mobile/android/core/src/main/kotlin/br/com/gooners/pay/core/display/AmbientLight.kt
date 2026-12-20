package br.com.gooners.pay.core.display

/**
 * When the light around the phone calls for the sunlight theme (docs/06 §3). It turns bright
 * once the light sensor has read above 20,000 lux for 3 seconds, and dim again once it has read
 * below 10,000 lux for 30 seconds. Between the two thresholds, or before a reading has held long
 * enough, nothing changes: a passing cloud does not flicker the screen.
 *
 * The light sensor reports only changes, so feed the last reading again every second as well as
 * every new one.
 */
class AmbientLight(
    private val brightAbove: Float = 20_000f,
    private val brightAfterMillis: Long = 3_000,
    private val dimBelow: Float = 10_000f,
    private val dimAfterMillis: Long = 30_000,
) {
    /** Whether it is bright now. */
    var bright = false
        private set

    /** Since when the readings have been on the other side of the threshold. */
    private var crossingSince: Long? = null

    /** Takes a reading in lux at a monotonic time in milliseconds and returns [bright]. */
    fun update(lux: Float, atMillis: Long): Boolean {
        val crossing = if (bright) lux < dimBelow else lux > brightAbove
        if (!crossing) {
            crossingSince = null
            return bright
        }
        val since = crossingSince ?: atMillis.also { crossingSince = it }
        if (atMillis - since >= if (bright) dimAfterMillis else brightAfterMillis) {
            bright = !bright
            crossingSince = null
        }
        return bright
    }
}
