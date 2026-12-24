package br.com.gooners.pay.ui

import androidx.compose.animation.core.RepeatMode
import androidx.compose.animation.core.animateFloat
import androidx.compose.animation.core.infiniteRepeatable
import androidx.compose.animation.core.rememberInfiniteTransition
import androidx.compose.animation.core.tween
import androidx.compose.foundation.Canvas
import androidx.compose.foundation.background
import androidx.compose.foundation.border
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.BoxWithConstraints
import androidx.compose.foundation.layout.ColumnScope
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.offset
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.runtime.withFrameMillis
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.geometry.CornerRadius
import androidx.compose.ui.geometry.Offset
import androidx.compose.ui.graphics.drawscope.Stroke
import androidx.compose.ui.graphics.graphicsLayer
import androidx.compose.ui.layout.onGloballyPositioned
import androidx.compose.ui.layout.positionOnScreen
import androidx.compose.ui.platform.LocalConfiguration
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.platform.LocalDensity
import androidx.compose.ui.platform.LocalView
import androidx.compose.ui.semantics.LiveRegionMode
import androidx.compose.ui.semantics.clearAndSetSemantics
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.liveRegion
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextAlign
import androidx.compose.ui.unit.dp
import br.com.gooners.pay.core.Money
import br.com.gooners.pay.core.checkout.CheckoutState
import br.com.gooners.pay.core.display.CardLayout
import br.com.gooners.pay.core.display.CardLights
import br.com.gooners.pay.core.display.Spot
import br.com.gooners.pay.reader.antennaSpot

private const val CIRCLE = 140f

/**
 * The card's two moments, laid out alike: where to hold it ([waiting]), and then that it was read
 * and can go (docs/05 §2.7). When the phone says where its antenna is, the circle is drawn over it.
 */
@Composable
internal fun CardScreen(amount: Money, waiting: CheckoutState.WaitingForCard?, feedback: Feedback, cancel: () -> Unit) {
    val read = waiting == null
    val still = remember { feedback.reduceMotion() }
    val view = LocalView.current
    if (read) LaunchedEffect(Unit) { feedback.cardRead(view) }
    val context = LocalContext.current
    val antenna = remember(LocalConfiguration.current) { antennaSpot(context) }
    var corner by remember { mutableStateOf<Offset?>(null) } // of this area on the screen: known once it is there
    BoxWithConstraints(Modifier.fillMaxSize().onGloballyPositioned { corner = it.positionOnScreen() }) {
        val from = corner
        val at = if (antenna == null || from == null) null else with(LocalDensity.current) {
            // The heights of the texts, larger ones for those who asked for them. What does not fit scrolls.
            CardLayout.of(maxWidth.value, maxHeight.value, Spot((antenna.x - from.x).toDp().value, (antenna.y - from.y).toDp().value),
                radius = CIRCLE / 2, amount = 88 * fontScale, words = 100 + 140 * fontScale)
        }
        if (at != null) {
            val top = (at.y - CIRCLE / 2).dp
            Circle(read, still, Modifier.offset((at.x - CIRCLE / 2).dp, top))
            if (at.amountAbove) Box(Modifier.fillMaxWidth().height(top).padding(horizontal = 16.dp), contentAlignment = Alignment.Center) { Amount(amount) }
            Box(Modifier.padding(top = top + CIRCLE.dp)) {
                FillColumn {
                    Lights(read, still)
                    if (!at.amountAbove) Amount(amount)
                    Words(waiting, "Encoste o cartão atrás do celular, na altura do círculo.", cancel)
                }
            }
        } else if (antenna == null || from != null) {
            FillColumn {
                Amount(amount)
                if (read) Circle(true, still) else PhoneBack(still)
                Lights(read, still)
                Words(waiting, "Encoste o cartão atrás do celular, perto do topo.", cancel)
            }
        }
    }
}

@Composable
private fun ColumnScope.Words(waiting: CheckoutState.WaitingForCard?, where: String, cancel: () -> Unit) {
    val title = when {
        waiting == null -> "Autorizando…"
        waiting.pin -> "Aproxime de novo e digite a senha"
        else -> "Aproxime o cartão"
    }
    Text(title, style = MaterialTheme.typography.titleLarge, textAlign = TextAlign.Center, modifier = Modifier.semantics { liveRegion = LiveRegionMode.Polite })
    if (waiting == null) return Hint("Cartão lido: já pode retirar.")
    if (waiting.pin) Hint("O banco do cliente pediu a senha do cartão. Nada foi cobrado ainda.")
    Hint(where)
    Hint(waiting.readerName)
    Spacer(Modifier.weight(1f))
    TextButton(cancel, Modifier.fillMaxWidth(), border = controlBorder) { Text("Cancelar") }
}

/** The scale of what breathes while it waits, unless the system asks for less motion. */
@Composable
private fun breath(still: Boolean): Float {
    val pulse = rememberInfiniteTransition(label = "tap").animateFloat(1f, 1.12f, infiniteRepeatable(tween(motion(900)), RepeatMode.Reverse), label = "pulse")
    return if (still) 1f else pulse.value
}

/** Over the antenna: where to hold the card, and then the wait for the bank. */
@Composable
private fun Circle(read: Boolean, still: Boolean, modifier: Modifier = Modifier) = Box(modifier.size(CIRCLE.dp), contentAlignment = Alignment.Center) {
    if (read) return@Box CircularProgressIndicator(Modifier.size(64.dp))
    val color = MaterialTheme.colorScheme.primary
    val scale = breath(still)
    Box(Modifier.fillMaxSize().graphicsLayer { scaleX = scale; scaleY = scale }.border(4.dp, color, CircleShape), contentAlignment = Alignment.Center) {
        Text("Aproxime\naqui", color = color, textAlign = TextAlign.Center, fontWeight = FontWeight.SemiBold)
    }
}

/** For a phone that does not say where its antenna is: the back of a phone, with the usual place. */
@Composable
private fun PhoneBack(still: Boolean) {
    val edge = MaterialTheme.colorScheme.outline
    val place = MaterialTheme.colorScheme.primary
    val scale = breath(still)
    Canvas(Modifier.size(width = 80.dp, height = CIRCLE.dp).semantics { contentDescription = "As costas de um celular, com o lugar do cartão perto do topo" }) {
        drawRoundRect(edge, style = Stroke(3.dp.toPx()), cornerRadius = CornerRadius(14.dp.toPx()))
        drawCircle(place, radius = 22.dp.toPx() * scale, center = Offset(size.width / 2, size.height * 0.3f), style = Stroke(4.dp.toPx()))
    }
}

/** A reader's four lights. They repeat what the words say, so a screen reader passes over them. */
@Composable
private fun Lights(read: Boolean, still: Boolean) {
    var since by remember(read) { mutableStateOf(if (read) 0L else null) }
    if (read) LaunchedEffect(Unit) {
        val start = withFrameMillis { it }
        val skip = if (still) CardLights.RUN_MILLIS else 0 // all at once, for those who asked for less motion
        do since = withFrameMillis { it } - start + skip while (since!! < CardLights.READ_MILLIS)
    }
    val on = MaterialTheme.colorScheme.primary
    val off = MaterialTheme.colorScheme.outline
    Row(Modifier.padding(vertical = 4.dp).clearAndSetSemantics {}, horizontalArrangement = Arrangement.spacedBy(16.dp)) {
        repeat(CardLights.COUNT) { i ->
            Box(Modifier.size(14.dp).then(if (i < CardLights.lit(since)) Modifier.background(on, CircleShape) else Modifier.border(2.dp, off, CircleShape)))
        }
    }
}
