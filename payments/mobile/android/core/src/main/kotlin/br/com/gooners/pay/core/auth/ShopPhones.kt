package br.com.gooners.pay.core.auth

import br.com.gooners.pay.core.api.Device
import br.com.gooners.pay.core.api.Enrollment
import br.com.gooners.pay.core.nostr.Bech32
import br.com.gooners.pay.core.toHex
import br.com.gooners.pay.core.wording.Wording
import java.time.ZoneId

/** One of the shop's phones on the screen "Aparelhos" (docs/02 §8.10). */
data class ShopPhone(
    /** The platform's ID; null while it has not answered and only the owner's own list is known. */
    val id: String?,
    val pubkeyHex: String,
    val platform: String,
    val name: String,
    /** What is known of it, in words. */
    val line: String,
    val own: Boolean,
    /** Stopped, and still on the owner's list: the owner takes it off, or gives it back. */
    val stopped: Boolean,
    /** Another phone of the shop stopped it, so payouts wait for that answer. */
    val holdsPayouts: Boolean,
) {
    companion object {
        /** What the platform says of the shop's phones: those that wait for the owner's answer, this one, then the others. */
        fun of(devices: List<Device>, ownPubkeyHex: String, zone: ZoneId = ZoneId.systemDefault()): List<ShopPhone> =
            devices.filter { it.status == "active" || it.listed }.map { d ->
                val pub = Bech32.decode("npub", d.deviceNpub).toHex()
                val stopped = d.status != "active"
                ShopPhone(d.id, pub, d.platform, Wording.phone(d), Wording.phoneLine(d, devices, zone), pub == ownPubkeyHex, stopped,
                    stopped && d.revokedBy == "device" && d.revokedByDevice != d.id)
            }.sortedBy { if (it.stopped) 0 else if (it.own) 1 else 2 }

        /** The owner's own list, while the platform does not answer. */
        fun of(list: List<DeviceList.Entry>, ownPubkeyHex: String): List<ShopPhone> =
            list.map { ShopPhone(null, it.pubkeyHex, it.platform, it.label.ifBlank { Wording.system(it.platform) }, Wording.system(it.platform), it.pubkeyHex == ownPubkeyHex, stopped = false, holdsPayouts = false) }
    }
}

/**
 * The owner's phone was stopped and is back in the owner's hands: with a new code, the root key it
 * still holds signs a list that names it again. Refuses a code that is not for that.
 */
fun Enrollment.leadsBack(merchantId: String, rootPubkeyHex: String) {
    require(this.merchantId == merchantId) { Wording.OTHER_SHOP }
    require(rootNpub != null && Bech32.decode("npub", rootNpub).toHex() == rootPubkeyHex) { Wording.OTHER_ROOT }
}
