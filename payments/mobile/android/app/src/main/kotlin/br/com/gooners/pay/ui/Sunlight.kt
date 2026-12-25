package br.com.gooners.pay.ui

import android.content.Context
import android.hardware.Sensor
import android.hardware.SensorEvent
import android.hardware.SensorEventListener
import android.hardware.SensorManager
import android.os.SystemClock
import androidx.compose.runtime.Composable
import androidx.compose.runtime.State
import androidx.compose.runtime.remember
import androidx.compose.ui.platform.LocalContext
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import br.com.gooners.pay.core.display.AmbientLight
import kotlinx.coroutines.channels.awaitClose
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.callbackFlow
import kotlinx.coroutines.flow.distinctUntilChanged
import kotlinx.coroutines.launch

/**
 * Whether the light around the phone calls for the sunlight theme (docs/06 §3), from the light
 * sensor while the app is on screen. Always false on a phone without one.
 */
@Composable
fun rememberBrightLight(): State<Boolean> {
    val context = LocalContext.current
    val flow = remember(context) { brightLight(context.applicationContext) }
    return flow.collectAsStateWithLifecycle(initialValue = false)
}

/** Whether the phone has a light sensor: without one the sunlight theme cannot come on by itself. */
@Composable
fun hasLightSensor(): Boolean {
    val context = LocalContext.current
    return remember(context) { context.getSystemService(SensorManager::class.java)?.getDefaultSensor(Sensor.TYPE_LIGHT) != null }
}

private fun brightLight(context: Context): Flow<Boolean> = callbackFlow {
    val sensors = context.getSystemService(SensorManager::class.java)
    val sensor = sensors?.getDefaultSensor(Sensor.TYPE_LIGHT)
    if (sensors == null || sensor == null) {
        awaitClose()
        return@callbackFlow
    }
    // The listener and the ticker both run on the main thread: no locking needed.
    val light = AmbientLight()
    var lux = 0f
    fun emit() = trySend(light.update(lux, SystemClock.elapsedRealtime()))
    val listener = object : SensorEventListener {
        override fun onSensorChanged(event: SensorEvent) {
            lux = event.values[0]
            emit()
        }

        override fun onAccuracyChanged(sensor: Sensor?, accuracy: Int) = Unit
    }
    sensors.registerListener(listener, sensor, SensorManager.SENSOR_DELAY_NORMAL)
    // The sensor reports only changes: a steady reading still counts toward the hold times.
    val ticker = launch {
        while (true) {
            delay(1_000)
            emit()
        }
    }
    awaitClose {
        ticker.cancel()
        sensors.unregisterListener(listener)
    }
}.distinctUntilChanged()
