package br.com.gooners.pay.reader

import android.content.Context
import android.nfc.NfcAdapter
import android.os.Build
import android.view.Surface
import android.view.WindowManager
import br.com.gooners.pay.core.display.Spot

/**
 * Where this phone's NFC antenna is behind the screen, in the screen's pixels (docs/05 §2.7); null
 * when the phone does not say (before Android 14, or its maker left it out) or is not held upright.
 * [activity] is the one on screen.
 */
fun antennaSpot(activity: Context): Spot? {
    if (Build.VERSION.SDK_INT < Build.VERSION_CODES.UPSIDE_DOWN_CAKE || activity.display?.rotation != Surface.ROTATION_0) return null
    val phone = runCatching { NfcAdapter.getDefaultAdapter(activity)?.nfcAntennaInfo }.getOrNull() ?: return null
    val screen = activity.getSystemService(WindowManager::class.java).maximumWindowMetrics.bounds
    return phone.availableNfcAntennas.firstNotNullOfOrNull {
        Spot.ofAntenna(phone.deviceWidth, phone.deviceHeight, it.locationX, it.locationY,
            fromBottom = Build.VERSION.SDK_INT == Build.VERSION_CODES.UPSIDE_DOWN_CAKE, screen.width(), screen.height())
    }
}
