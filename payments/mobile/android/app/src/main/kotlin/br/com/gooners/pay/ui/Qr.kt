package br.com.gooners.pay.ui

import android.content.ClipData
import android.content.Context
import android.content.Intent
import android.graphics.Bitmap
import android.graphics.Canvas as AndroidCanvas
import android.graphics.Color as AndroidColor
import android.graphics.Paint
import android.graphics.Rect
import android.graphics.Typeface
import androidx.compose.foundation.Image
import androidx.compose.foundation.background
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.runtime.Composable
import androidx.compose.runtime.remember
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.FilterQuality
import androidx.compose.ui.graphics.asImageBitmap
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.unit.Dp
import androidx.compose.ui.unit.dp
import androidx.core.content.FileProvider
import androidx.core.graphics.createBitmap
import com.google.zxing.BarcodeFormat
import com.google.zxing.EncodeHintType
import com.google.zxing.qrcode.QRCodeWriter
import com.google.zxing.qrcode.decoder.ErrorCorrectionLevel
import java.io.File

/** One pixel for each module, with a quiet zone around them. */
private fun qrBitmap(text: String): Bitmap {
    val m = QRCodeWriter().encode(text, BarcodeFormat.QR_CODE, 0, 0, mapOf(EncodeHintType.ERROR_CORRECTION to ErrorCorrectionLevel.M, EncodeHintType.MARGIN to 2))
    val px = IntArray(m.width * m.height) { if (m[it % m.width, it / m.width]) 0xFF000000.toInt() else 0xFFFFFFFF.toInt() }
    return Bitmap.createBitmap(px, m.width, m.height, Bitmap.Config.ARGB_8888)
}

/**
 * A code as a page to print (A4 at 150 dots an inch), with the shop's name and [above] over it and
 * [below] under it, handed to another app as [file]: this one's screens take no screenshots.
 */
fun sharePoster(context: Context, shop: String, code: String, above: List<String>, below: List<String>, file: String) {
    val page = createBitmap(1240, 1754)
    val canvas = AndroidCanvas(page)
    canvas.drawColor(AndroidColor.WHITE)
    fun line(text: String, y: Float, size: Float, bold: Boolean = false) {
        val paint = Paint(Paint.ANTI_ALIAS_FLAG).apply { textAlign = Paint.Align.CENTER; textSize = size; typeface = if (bold) Typeface.DEFAULT_BOLD else Typeface.DEFAULT }
        val width = paint.measureText(text)
        if (width > 1100f) paint.textSize = size * 1100f / width // a long name shrinks to the page
        canvas.drawText(text, 620f, y, paint)
    }
    line(shop, 300f, 84f, bold = true)
    above.forEachIndexed { i, text -> line(text, 400f + 80 * i, 52f) }
    val top = 390 + 80 * above.size
    canvas.drawBitmap(qrBitmap(code), null, Rect(220, top, 1020, top + 800), Paint()) // unfiltered: the modules keep their edges
    below.forEachIndexed { i, text -> line(text, top + 900f + 70 * i, 40f) }
    val out = File(File(context.cacheDir, "shared").apply { mkdirs() }, file)
    out.outputStream().use { page.compress(Bitmap.CompressFormat.PNG, 100, it) }
    val uri = FileProvider.getUriForFile(context, "${context.packageName}.files", out)
    val send = Intent(Intent.ACTION_SEND).setType("image/png").putExtra(Intent.EXTRA_STREAM, uri).addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION)
    send.clipData = ClipData.newRawUri(null, uri)
    context.startActivity(Intent.createChooser(send, null))
}

/** A QR code, always dark on white with a quiet zone so any camera reads it. */
@Composable
fun QrCode(text: String, description: String, modifier: Modifier = Modifier, size: Dp = 260.dp) {
    val bitmap = remember(text) { qrBitmap(text).asImageBitmap() }
    Image(bitmap, null, filterQuality = FilterQuality.None,
        modifier = modifier.size(size).background(Color.White).padding(4.dp).semantics { contentDescription = description })
}
