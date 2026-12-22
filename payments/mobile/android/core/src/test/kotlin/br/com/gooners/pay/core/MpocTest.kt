package br.com.gooners.pay.core

import br.com.gooners.pay.core.mpoc.Dukpt
import br.com.gooners.pay.core.mpoc.EmulatedMpoc
import br.com.gooners.pay.core.mpoc.MpocCardReader
import br.com.gooners.pay.core.mpoc.MpocRequest
import br.com.gooners.pay.core.mpoc.MpocResult
import br.com.gooners.pay.core.mpoc.MpocSdk
import br.com.gooners.pay.core.mpoc.PinBlock
import br.com.gooners.pay.core.sandbox.CardReadException
import br.com.gooners.pay.core.sandbox.EmvApplication
import br.com.gooners.pay.core.sandbox.SandboxCardReader
import kotlinx.coroutines.runBlocking
import org.junit.Assert.assertArrayEquals
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Assert.fail
import org.junit.Test
import javax.crypto.Cipher
import javax.crypto.spec.SecretKeySpec

/** The MPoC seam: TDES DUKPT as the platform decrypts it, PIN blocks, and the reader's checks on an SDK's blobs. */
class MpocTest {
    private val bdk = "0123456789ABCDEFFEDCBA9876543210".hexToBytes()

    private fun hex(b: ByteArray) = b.toHex().uppercase()

    // ANSI X9.24-1:2009 Annex A: the BDK above, the initial KSN FFFF9876543210E00000, and PIN 1234
    // for PAN 4012345678909 encrypted at each counter (the platform's carddata tests use the same).
    @Test fun ansiExamples() {
        assertEquals("6AC292FAA1315B4D858AB3A3D7D5933A", hex(Dukpt.ipek(bdk, "FFFF9876543210E00000".hexToBytes())))
        assertEquals("042666B49184CFA368DE9628D0397BC9", hex(Dukpt.transactionKey(bdk, "FFFF9876543210E00001".hexToBytes())))
        assertEquals("042666B49184CF5C68DE9628D0397B36", hex(Dukpt.pinKey(bdk, "FFFF9876543210E00001".hexToBytes())))
        val clear = PinBlock.format0("1234", "4012345678909")
        assertEquals("041274EDCBA9876F", hex(clear))
        mapOf("FFFF9876543210E00001" to "1B9C1845EB993A7A", "FFFF9876543210E00002" to "10A01C8D02C69107",
            "FFFF9876543210E00003" to "18DC07B94797B466").forEach { (ksn, want) ->
            assertEquals(ksn, want, hex(Dukpt.encryptPin(bdk, ksn, clear)))
            // The platform's side: the same block decrypts under the transaction's PIN key.
            val k = Dukpt.pinKey(bdk, ksn.hexToBytes())
            val c = Cipher.getInstance("DESede/ECB/NoPadding").apply { init(Cipher.DECRYPT_MODE, SecretKeySpec(k + k.copyOfRange(0, 8), "DESede")) }
            assertArrayEquals(clear, c.doFinal(want.hexToBytes()))
        }
        // The API reference's example (docs/02 §4.5): PIN 1234 for the Visa test card 4761739001010119.
        assertEquals("946C5CBADCDEF17B", hex(Dukpt.encryptPin(bdk, "FFFF9876543210E00011", PinBlock.format0("1234", "4761739001010119"))))
    }

    // The platform's pkg/pinblock tests use the same blocks.
    @Test fun pinBlocksInIsoFormat0() {
        assertEquals("041225EEEEEEEEEE", hex(PinBlock.format0("1234", "4111111111111111")))
        assertEquals("05926DCAAAAAABBB", hex(PinBlock.format0("92389", "5555555555554444")))
        assertEquals("0C123056789012FF", hex(PinBlock.format0("123456789012", "400000000004")))
        listOf("123" to "4111111111111111", "1234567890123" to "4111111111111111", "12a4" to "4111111111111111",
            "1234" to "41111111111", "1234" to "41111111111111111111", "1234" to "4111-1111-1111").forEach { (pin, pan) ->
            assertTrue("$pin $pan", runCatching { PinBlock.format0(pin, pan) }.isFailure)
        }
    }

    // The same TLV, KSN and BDK through the platform's carddata.EncryptDUKPT (Go) gave these bytes:
    // a blob from this code decrypts on the platform.
    @Test fun matchesThePlatform() {
        val tlv = ("5A0847617390010101195F24032912315F340101" + "4F07A0000000031010" + "57114761739001010119D2912201114380448F" +
            "9F2608A1B2C3D4E5F607089F2701809F3704C0FFEE119F3602001C9A032611089C0100" + "5F2002544F").hexToBytes()
        val ksn = "FFFF9876543210E00007"
        assertEquals("0C8F780B7C8B49D0AE84A9EB2A6CE660", hex(Dukpt.transactionKey(bdk, ksn.hexToBytes())))
        assertEquals("E613858B288B6ACAA7AE454931B21C56", hex(Dukpt.dataKey(bdk, ksn.hexToBytes())))
        val ct = Dukpt.encrypt(bdk, ksn, tlv)
        assertEquals("A8B091CCF3C512AC66E9C4F7CA29D262EC1E4D46A513AB1732095F70DF3FF32AB84AE4661500CB9877AEED8AEA7B7F927CE3DD92A44D8DCF" +
            "B21429AFC0600CFCA07E0BDBAFE17FB5B8909501499C45317377F6310B66B367", hex(ct))
        assertArrayEquals(tlv + ByteArray(ct.size - tlv.size), Dukpt.decrypt(bdk, ksn, ct))
    }

    @Test fun theEmulatedReaderSendsATestCardUnderDukpt() = runBlocking {
        val sdk = EmulatedMpoc(bdk, SandboxCardReader.TestCard.MASTERCARD)
        val reader = MpocCardReader(sdk)
        val first = reader.read(Money(12_990), EmvApplication.CREDIT)
        val second = reader.read(Money(500), EmvApplication.DEBIT)
        assertEquals(Dukpt.FORMAT_TDES, first.format)
        assertEquals("FFFF9876543210E00001", first.ksn)
        assertEquals("FFFF9876543210E00002", second.ksn)
        val tlv = hex(Dukpt.decrypt(bdk, first.ksn, first.ciphertext))
        val pan = sdk.panOf(SandboxCardReader.TestCard.MASTERCARD)
        assertTrue(pan.startsWith("555555") && pan.endsWith("4444") && SandboxCardReader.luhn(pan))
        assertTrue(tlv, tlv.startsWith("5A08$pan" + "5F2403291130" + "4F07A0000000041010"))
        assertTrue(tlv, "9F3602" + "0001" in tlv && "9F0206000000012990" in tlv && "5F2A020986" in tlv)
        // The same card's next tap counts on, under the next transaction's key.
        assertTrue("9F3602" + "0002" in hex(Dukpt.decrypt(bdk, second.ksn, second.ciphertext)))
        assertNull(first.pin)

        // Asked for the PIN, the "customer" types the sandbox's test PIN, under the same transaction's PIN key.
        val withPin = reader.read(Money(25_065), EmvApplication.DEBIT, pin = true)
        assertEquals("FFFF9876543210E00003", withPin.ksn)
        val pin = withPin.pin!!
        assertEquals(Dukpt.PIN_FORMAT_TDES, pin.format)
        assertEquals(withPin.ksn, pin.ksn)
        assertEquals(hex(Dukpt.encryptPin(bdk, pin.ksn, PinBlock.format0(PinBlock.TEST_PIN, pan))), hex(pin.block))
        sdk.testPin = "4321"
        val wrong = reader.read(Money(25_065), EmvApplication.DEBIT, pin = true).pin!!
        assertEquals(hex(Dukpt.encryptPin(bdk, wrong.ksn, PinBlock.format0("4321", pan))), hex(wrong.block))
    }

    private fun sdk(blobFormat: String = Dukpt.FORMAT_TDES, result: MpocResult) = object : MpocSdk {
        override val product = "test-mpoc/1"
        override val readerName = "SDK de teste"
        override val format = blobFormat
        var asked: MpocRequest? = null
        override suspend fun readCard(request: MpocRequest): MpocResult = result.also { asked = request }
    }

    private fun refused(reader: MpocCardReader, pin: Boolean = false): String = runBlocking {
        try {
            reader.read(Money(100), EmvApplication.CREDIT, pin)
            fail("read")
            ""
        } catch (e: CardReadException) {
            e.message!!
        }
    }

    @Test fun theReaderForwardsTheSdksBlobAndRefusesWhatThePlatformCannotRead() = runBlocking {
        val ct = ByteArray(16) { it.toByte() }
        val s = sdk(result = MpocResult.Read("ffff9876543210e00001", ct))
        val card = MpocCardReader(s).read(Money(12_990), EmvApplication.DEBIT)
        assertEquals("FFFF9876543210E00001", card.ksn) // the API takes uppercase hex
        assertArrayEquals(ct, card.ciphertext)
        assertEquals(MpocRequest(Money(12_990), EmvApplication.DEBIT), s.asked)
        assertEquals("000000012990", s.asked!!.amountAuthorised)
        assertEquals("SDK de teste", MpocCardReader(s).name)
        // AES DUKPT: a 12-byte KSN and whole AES blocks.
        assertEquals(Dukpt.FORMAT_AES128, MpocCardReader(sdk(Dukpt.FORMAT_AES128, MpocResult.Read("FFFF9876543210E000000001", ct))).read(Money(1), EmvApplication.CREDIT).format)

        // The PIN: asked for when the bank wants it, forwarded under its own KSN (the card's by default).
        val pinBlock = ByteArray(8) { (0xA0 + it).toByte() }
        val p = sdk(result = MpocResult.Read("FFFF9876543210E00001", ct, pinBlock))
        val withPin = MpocCardReader(p).read(Money(25_065), EmvApplication.DEBIT, pin = true)
        assertEquals(MpocRequest(Money(25_065), EmvApplication.DEBIT, pin = true), p.asked)
        assertEquals(Dukpt.PIN_FORMAT_TDES, withPin.pin!!.format)
        assertEquals("FFFF9876543210E00001", withPin.pin!!.ksn)
        assertArrayEquals(pinBlock, withPin.pin!!.block)
        assertEquals("FFFF9876543210E00002", MpocCardReader(sdk(result = MpocResult.Read("FFFF9876543210E00001", ct, pinBlock, "ffff9876543210e00002")))
            .read(Money(1), EmvApplication.DEBIT).pin!!.ksn) // a card whose CVM list asked for the PIN: the SDK took it unasked
        val aesPin = MpocCardReader(sdk(Dukpt.FORMAT_AES128, MpocResult.Read("FFFF9876543210E000000001", ct, ByteArray(16)))).read(Money(1), EmvApplication.DEBIT, pin = true).pin!!
        assertEquals(Dukpt.PIN_FORMAT_AES128 to "FFFF9876543210E000000001", aesPin.format to aesPin.ksn)

        val misconfigured = listOf(
            sdk("dev-aesgcm-v1", MpocResult.Read("FFFF9876543210E00001", ct)),
            sdk(result = MpocResult.Read("FFFF9876543210E0000", ct)),
            sdk(result = MpocResult.Read("FFFF9876543210E0000G", ct)),
            sdk(result = MpocResult.Read("FFFF9876543210E00001", ByteArray(0))),
            sdk(result = MpocResult.Read("FFFF9876543210E00001", ByteArray(12))),
            sdk(Dukpt.FORMAT_AES128, MpocResult.Read("FFFF9876543210E00001", ct)),
            sdk(Dukpt.FORMAT_AES128, MpocResult.Read("FFFF9876543210E000000001", ByteArray(24))),
            sdk(result = MpocResult.Read("FFFF9876543210E00001", ct, ByteArray(16))),
            sdk(result = MpocResult.Read("FFFF9876543210E00001", ct, pinBlock, "FFFF9876543210E0000")),
            sdk(Dukpt.FORMAT_AES128, MpocResult.Read("FFFF9876543210E000000001", ct, pinBlock)),
        )
        misconfigured.forEach { assertEquals(MpocCardReader.MISCONFIGURED, refused(MpocCardReader(it))) }
        // Asked for the PIN and given none: the bank would only ask again.
        assertEquals(MpocCardReader.MISCONFIGURED, refused(MpocCardReader(sdk(result = MpocResult.Read("FFFF9876543210E00001", ct))), pin = true))
        MpocResult.Reason.entries.forEach {
            assertEquals(it.message, refused(MpocCardReader(sdk(result = MpocResult.Failed(it)))))
            assertTrue(it.name, "Nenhum valor foi cobrado." in it.message)
        }
    }
}
