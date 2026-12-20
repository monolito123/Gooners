package br.com.gooners.pay.core

import br.com.gooners.pay.core.display.AmbientLight
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

class AmbientLightTest {
    /** The readings at each second from [from] to [to], inclusive. */
    private fun AmbientLight.hold(lux: Float, from: Long, to: Long): List<Boolean> = (from..to step 1_000).map { update(lux, it) }

    @Test
    fun sunTurnsItBrightAfterThreeSecondsAndShadeDimAfterThirty() {
        val light = AmbientLight()
        assertEquals(listOf(false, false, false, true), light.hold(25_000f, 0, 3_000))
        // A cloud (between the thresholds) changes nothing.
        assertTrue(light.hold(15_000f, 4_000, 60_000).all { it })
        // Shade: still bright for 29 seconds, dim at 30.
        assertTrue(light.hold(5_000f, 61_000, 90_000).all { it })
        assertFalse(light.update(5_000f, 91_000))
        assertFalse(light.bright)
    }

    @Test
    fun anInterruptedReadingStartsOver() {
        val light = AmbientLight()
        light.update(25_000f, 0)
        light.update(25_000f, 2_000)
        assertFalse(light.update(19_000f, 2_500)) // not above 20,000: the 3 seconds start again
        assertFalse(light.update(25_000f, 3_000))
        assertFalse(light.update(25_000f, 5_999))
        assertTrue(light.update(25_000f, 6_000))
        // Back in the sun for a moment during the shade does the same for the 30 seconds.
        light.update(5_000f, 10_000)
        light.update(25_000f, 30_000)
        assertTrue(light.update(5_000f, 31_000))
        assertTrue(light.update(5_000f, 60_999))
        assertFalse(light.update(5_000f, 61_000))
    }

    @Test
    fun indoorsItNeverTurnsBright() {
        val light = AmbientLight()
        assertTrue(light.hold(800f, 0, 120_000).none { it })
        assertTrue(light.hold(20_000f, 121_000, 200_000).none { it }) // exactly the threshold is not above it
    }
}
