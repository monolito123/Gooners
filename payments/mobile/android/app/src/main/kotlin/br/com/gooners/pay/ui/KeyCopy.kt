package br.com.gooners.pay.ui

import androidx.activity.compose.rememberLauncherForActivityResult
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.input.KeyboardCapitalization
import androidx.compose.ui.text.input.KeyboardType
import androidx.compose.ui.text.input.PasswordVisualTransformation
import androidx.compose.ui.text.input.VisualTransformation
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import br.com.gooners.pay.MainViewModel
import br.com.gooners.pay.core.auth.KeyCopy
import br.com.gooners.pay.core.wording.Wording
import com.journeyapps.barcodescanner.ScanContract
import com.journeyapps.barcodescanner.ScanOptions

/** The owner's: the shop's key under a password, to keep where the paper would be at risk (docs/03 §4.1). */
@Composable
internal fun KeyCopyCard(vm: MainViewModel, busy: Boolean) = SectionCard {
    val copy by vm.keyCopy.collectAsStateWithLifecycle()
    var choosing by rememberSaveable { mutableStateOf(false) }
    CardHeader("Cópia da chave com senha")
    val made = copy
    when {
        made != null -> Made(vm, made) { choosing = false }
        choosing -> ChoosePassword(vm, busy) { choosing = false }
        else -> {
            Hint(Wording.KEY_COPY)
            SecondaryButton("Fazer uma cópia", enabled = !busy) { choosing = true }
        }
    }
}

@Composable
private fun ChoosePassword(vm: MainViewModel, busy: Boolean, cancel: () -> Unit) {
    // Never saved: they live only while this card is open.
    var password by remember { mutableStateOf("") }
    var again by remember { mutableStateOf("") }
    var shown by remember { mutableStateOf(false) }
    Hint(Wording.KEY_COPY_PASSWORD)
    PasswordField("Senha da cópia", password, shown) { password = it }
    PasswordField("A mesma senha, de novo", again, shown) { again = it }
    TextButton({ shown = !shown }, Modifier.fillMaxWidth(), border = controlBorder) { Text(if (shown) "Esconder a senha" else "Mostrar a senha") }
    PrimaryButton("Fazer a cópia", enabled = !busy && password.isNotBlank() && again.isNotBlank()) { vm.copyRootKey(password, again) }
    TextButton(cancel, Modifier.fillMaxWidth(), border = controlBorder) { Text("Cancelar") }
}

@Composable
private fun Made(vm: MainViewModel, copy: String, close: () -> Unit) {
    val context = LocalContext.current
    val shop = vm.settings.tradeName
    Hint(Wording.KEY_COPY_MADE)
    Box(Modifier.fillMaxWidth(), contentAlignment = Alignment.Center) { QrCode(copy, "QR Code da cópia da chave") }
    PrimaryButton("Guardar o código") { shareText(context, Wording.keyCopy(shop, copy)) }
    SecondaryButton("Imprimir a folha") { sharePoster(context, shop.ifBlank { "goonersPAY" }, copy, listOf("Cópia da chave da loja"), Wording.KEY_COPY_PAPER, "chave-da-loja.png") }
    TextButton({
        close()
        vm.closeKeyCopy()
    }, Modifier.fillMaxWidth(), border = controlBorder) { Text("Fechar") }
}

/** The root key on the phone that replaces the one the owner lost: from the paper, or from a copy and its password. */
@Composable
internal fun TypeRootKey(busy: Boolean, use: (String, String) -> Unit, back: () -> Unit) {
    var key by remember { mutableStateOf("") } // never saved, like the password
    var password by remember { mutableStateOf("") }
    var shown by remember { mutableStateOf(false) }
    val copy = remember(key) { KeyCopy.find(key) != null }
    val scan = rememberLauncherForActivityResult(ScanContract()) { result -> result.contents?.let { key = it } }
    Title("Digite a chave da loja")
    Hint(Wording.TYPE_ROOT)
    OutlinedTextField(key, { key = it }, label = { Text("Chave da loja") }, textStyle = MaterialTheme.typography.bodyLarge.copy(fontFamily = FontFamily.Monospace),
        keyboardOptions = KeyboardOptions(KeyboardCapitalization.None, autoCorrectEnabled = false, keyboardType = KeyboardType.Password), modifier = Modifier.fillMaxWidth())
    if (copy) {
        PasswordField("Senha da cópia", password, shown) { password = it }
        TextButton({ shown = !shown }, Modifier.fillMaxWidth(), border = controlBorder) { Text(if (shown) "Esconder a senha" else "Mostrar a senha") }
    } else {
        SecondaryButton("Ler o código da cópia", enabled = !busy) {
            scan.launch(ScanOptions().setDesiredBarcodeFormats(ScanOptions.QR_CODE).setPrompt("Leia o código da cópia").setBeepEnabled(false).setOrientationLocked(false))
        }
    }
    PrimaryButton("Usar esta chave", enabled = !busy && key.isNotBlank() && (!copy || password.isNotBlank())) { use(key, password) }
    TextButton(back, Modifier.fillMaxWidth(), border = controlBorder) { Text("Voltar") }
}

@Composable
private fun PasswordField(label: String, value: String, shown: Boolean, change: (String) -> Unit) = OutlinedTextField(value, change,
    label = { Text(label) }, singleLine = true, visualTransformation = if (shown) VisualTransformation.None else PasswordVisualTransformation(),
    keyboardOptions = KeyboardOptions(KeyboardCapitalization.None, autoCorrectEnabled = false, keyboardType = KeyboardType.Password), modifier = Modifier.fillMaxWidth())
