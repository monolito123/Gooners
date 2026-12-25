package br.com.gooners.pay.core

import br.com.gooners.pay.core.display.CardLayout
import br.com.gooners.pay.core.display.CardLights
import br.com.gooners.pay.core.display.Spot
import br.com.gooners.pay.core.display.Tone
import br.com.gooners.pay.core.mpoc.Dukpt
import br.com.gooners.pay.core.mpoc.EmulatedMpoc
import br.com.gooners.pay.core.mpoc.MpocCardReader
import br.com.gooners.pay.core.sandbox.EmvApplication
import br.com.gooners.pay.core.sandbox.SandboxCardReader
import kotlinx.coroutines.test.currentTime
import kotlinx.coroutines.test.runTest
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test
import kotlin.math.abs

class CardMomentTest {
    /** The Pixel 8 said 97 of its 146 mm on Android 14, from the bottom, and says 48 since Android 15, from the top. */
    @Test
    fun theAntennaIsFoundWhicheverEndItIsCountedFrom() {
        val before = Spot.ofAntenna(68, 146, 34, 97, fromBottom = true, 1080, 2400)!!
        val since = Spot.ofAntenna(68, 146, 34, 48, fromBottom = false, 1080, 2400)!!
        assertEquals(540f, since.x, 1f)
        assertEquals(789f, since.y, 1f)
        assertEquals(since.y, before.y, 17f) // the one millimetre between the two numbers
        assertEquals(1080 * 38 / 70f, Spot.ofAntenna(70, 150, 38, 97, fromBottom = true, 1080, 2400)!!.x, 1f) // the Pixel 7, off the middle
    }

    @Test
    fun numbersThatCannotBeRightAreNotUsed() {
        fun of(w: Int, h: Int, x: Int, y: Int, sw: Int = 1080, sh: Int = 2400, fromBottom: Boolean = false) = Spot.ofAntenna(w, h, x, y, fromBottom, sw, sh)
        assertNull(of(0, 0, 0, 0)) // Android's own values, where the maker said nothing
        for ((x, y) in listOf(0 to 48, 68 to 48, 34 to 0, 34 to 146, -5 to 48, 34 to 200)) assertNull("$x, $y", of(68, 146, x, y))
        // A maker that counts from the other end than its Android version.
        assertNull(of(68, 146, 34, 97))
        assertNull(of(68, 146, 34, 48, fromBottom = true))
        // An open fold: its inner screen has the shape of the body, the outer one does not. Nor has a phone lying on its side.
        assertNotNull(of(130, 155, 65, 60, 1812, 2176))
        assertNull(of(130, 155, 65, 60, 904, 2316))
        assertNull(of(68, 146, 34, 48, 2400, 1080))
        assertNull(of(68, 146, 34, 48, 0, 0))
    }

    /** An area of 411 by 720 dp under a status bar of 48, a circle of 140, 90 for the amount and 200 for the words. */
    @Test
    fun theCircleIsOverTheAntennaAndTheRestAroundIt() {
        fun of(y: Float, x: Float = 205f, height: Float = 720f) = CardLayout.of(411f, height, Spot(x, y), 70f, 90f, 200f)
        assertEquals(CardLayout(205f, 245f, amountAbove = true), of(245f)) // the Pixel 8's
        assertEquals(CardLayout(205f, 160f, amountAbove = true), of(160f))
        assertEquals(CardLayout(205f, 159f, amountAbove = false), of(159f)) // no room above
        assertEquals(CardLayout(120f, 70f, amountAbove = false), of(20f, x = 120f)) // by the cameras, on one side
        assertEquals(CardLayout(205f, 450f, amountAbove = true), of(450f))
        assertNull(of(451f)) // no room for the words
        assertNull(of(-1f)) // above this area
        assertNull(of(245f, x = 60f))
        assertNull(of(245f, x = 350f))
        assertNull(of(245f, height = 400f))
        assertNull(of(100f, height = 459f)) // the amount and the words both go below
        assertNotNull(of(100f, height = 460f))
    }

    @Test
    fun theLightsAreEveryTerminals() {
        assertEquals(1, CardLights.lit(null))
        assertEquals(listOf(1, 1, 2, 3, 4, 4, 4, 0, 0), listOf(0L, 62, 63, 125, 188, 250, 999, 1_000, 60_000).map(CardLights::lit))
    }

    /** Zero crossings a second are twice the frequency. Soft edges, no clipping. */
    @Test
    fun theTonesAreTheDocumentsTones() {
        val rate = 8_000
        fun hertz(s: List<Float>) = s.zipWithNext().count { (a, b) -> (a < 0) != (b < 0) } * rate / 2.0 / s.size
        val read = Tone.CARD_READ.samples(rate)
        assertEquals(rate / 2, read.size)
        assertEquals(1_500.0, hertz(read.toList()), 20.0)
        val approved = Tone.APPROVED.samples(rate).toList()
        assertEquals(((0.12 + 0.03 + 0.16) * rate).toInt(), approved.size)
        assertEquals(1_046.5, hertz(approved.take(960)), 60.0)
        assertEquals(1_568.0, hertz(approved.drop(1_200)), 60.0)
        assertEquals(220.0, hertz(Tone.DECLINED.samples(rate).toList()), 20.0)
        val asked = Tone.ASKED.samples(rate).toList()
        assertEquals(((0.12 + 0.08 + 0.12) * rate).toInt(), asked.size)
        assertEquals(659.3, hertz(asked.take(960)), 60.0)
        assertTrue(asked.subList(960, 1_600).all { it == 0f })
        assertEquals(asked.take(960), asked.drop(1_600))
        for (t in Tone.entries) {
            val s = t.samples(rate)
            assertTrue("$t clips", s.maxOf(::abs) in 0.2f..0.5f)
            assertTrue("$t clicks at its edges", abs(s.first()) + abs(s.last()) < 0.01f)
        }
    }

    /** The app gives its test readers a customer who takes a moment, so that the screen above can be seen. */
    @Test
    fun aTestReaderCanTakeItsTime() = runTest {
        SandboxCardReader(ByteArray(32)).read(Money(100), EmvApplication.CREDIT)
        assertEquals(0L, currentTime)
        SandboxCardReader(ByteArray(32), tapAfterMillis = 1_500).read(Money(100), EmvApplication.CREDIT)
        assertEquals(1_500L, currentTime)
        val card = MpocCardReader(EmulatedMpoc(ByteArray(16) { it.toByte() }, tapAfterMillis = 1_500)).read(Money(100), EmvApplication.CREDIT)
        assertEquals(3_000L, currentTime)
        assertEquals(Dukpt.FORMAT_TDES, card.format)
    }
}
