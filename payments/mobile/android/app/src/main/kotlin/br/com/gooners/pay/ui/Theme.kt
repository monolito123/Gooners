package br.com.gooners.pay.ui

import androidx.compose.foundation.BorderStroke
import androidx.compose.foundation.isSystemInDarkTheme
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material3.ButtonDefaults
import androidx.compose.material3.ColorScheme
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Shapes
import androidx.compose.material3.Typography
import androidx.compose.material3.darkColorScheme
import androidx.compose.material3.lightColorScheme
import androidx.compose.runtime.Composable
import androidx.compose.runtime.CompositionLocalProvider
import androidx.compose.runtime.ReadOnlyComposable
import androidx.compose.runtime.staticCompositionLocalOf
import androidx.compose.ui.platform.LocalDensity
import androidx.compose.ui.text.TextStyle
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.unit.Density
import androidx.compose.ui.unit.dp

// The app's theme, built from the generated tokens (DesignTokens.kt, from payments/design/tokens.json).

/** Sizes the screens use, from the tokens. */
object Tokens {
    val TouchMin = Sizes.TouchMin
    val KeypadKey = Sizes.KeypadKey
    val CtaHeight = Sizes.CtaHeight
}

/** The semantic colours of the theme in use, for what Material's roles do not name. */
val LocalSemantic = staticCompositionLocalOf { Themes.Dark }

/** The semantic colours of the theme in use. */
val semantic: SemanticColors
    @Composable @ReadOnlyComposable get() = LocalSemantic.current

/** Whether the sunlight theme is on (docs/06 §3). */
val LocalSunlight = staticCompositionLocalOf { false }

/** The outline of every control in the sunlight theme, 2 dp of black; none otherwise. */
val controlBorder: BorderStroke?
    @Composable @ReadOnlyComposable get() = if (LocalSunlight.current) BorderStroke(2.dp, semantic.border) else null

/** An outlined button's outline: the theme's own, or the sunlight theme's 2 dp of black. */
@Composable
fun outlinedBorder(enabled: Boolean = true): BorderStroke = controlBorder ?: ButtonDefaults.outlinedButtonBorder(enabled)

/** An animation's duration, shortened in the sunlight theme. */
@Composable
@ReadOnlyComposable
fun motion(millis: Int): Int = if (LocalSunlight.current) millis / 2 else millis

/** The system's font size settings go up in steps of 15%: sunlight type is one step larger. */
private const val SUNLIGHT_FONT_STEP = 1.15f

// Material's primary is also a text colour (text buttons, the selected tab): in light it is
// the action outline green, the shade that reads on white; filled buttons use action-fill.
// Every container role is mapped too, or Material's own defaults (lavender containers, a
// tinted elevation) would leak into the navigation bar, chips, cards and snackbars.
private fun scheme(s: SemanticColors, dark: Boolean): ColorScheme {
    val base = if (dark) darkColorScheme() else lightColorScheme()
    val primary = if (dark) s.actionFill else s.actionBorder
    val onStrong = if (dark) s.canvas else Palette.White
    return base.copy(
        primary = primary, onPrimary = if (dark) s.onAction else Palette.White,
        primaryContainer = s.actionFill, onPrimaryContainer = s.onAction,
        inversePrimary = if (dark) Palette.Mint700 else Palette.Mint400,
        secondary = s.infoText, onSecondary = onStrong,
        secondaryContainer = s.surfaceRaised, onSecondaryContainer = s.textPrimary,
        tertiary = s.attentionText, onTertiary = onStrong,
        tertiaryContainer = s.attentionFill, onTertiaryContainer = s.onAttention,
        background = s.canvas, onBackground = s.textPrimary,
        surface = s.surface, onSurface = s.textPrimary,
        surfaceVariant = s.surfaceRaised, onSurfaceVariant = s.textSecondary,
        surfaceTint = s.surface,
        inverseSurface = s.textPrimary, inverseOnSurface = s.canvas,
        surfaceBright = s.surface, surfaceDim = s.canvas,
        surfaceContainerLowest = s.canvas, surfaceContainerLow = s.surface, surfaceContainer = s.surface,
        surfaceContainerHigh = s.surfaceRaised, surfaceContainerHighest = s.surfaceRaised,
        outline = s.border, outlineVariant = s.border,
        error = s.alertText, onError = onStrong,
        errorContainer = s.alertFill, onErrorContainer = s.onAlert,
        scrim = Palette.Black,
    )
}

/** The type scale; in the sunlight theme every weight is 100 heavier (docs/06 §3). */
private fun typography(sunlight: Boolean): Typography {
    fun TextStyle.sunlit() = if (!sunlight) this else copy(fontWeight = FontWeight(((fontWeight ?: FontWeight.Normal).weight + 100).coerceAtMost(900)))
    return Typography(
        displayLarge = TypeScale.AmountDisplay.sunlit(),
        displaySmall = TypeScale.Kpi.sunlit(),
        headlineSmall = TypeScale.Headline.sunlit(),
        titleLarge = TypeScale.Title.sunlit(),
        bodyLarge = TypeScale.Body.sunlit(),
        bodyMedium = TypeScale.Body.copy(fontSize = TypeScale.Label.fontSize, lineHeight = TypeScale.Label.lineHeight).sunlit(),
        labelLarge = TypeScale.Label.sunlit(),
        labelSmall = TypeScale.Overline.sunlit(),
        bodySmall = TypeScale.Caption.sunlit(),
    )
}

private val type = typography(sunlight = false)
private val sunlitType = typography(sunlight = true)

private val shapes = Shapes(
    extraSmall = RoundedCornerShape(Radius.Sm),
    small = RoundedCornerShape(Radius.Sm),
    medium = RoundedCornerShape(Radius.Md),
    large = RoundedCornerShape(Radius.Lg),
    extraLarge = RoundedCornerShape(Radius.Xl),
)

/**
 * The app's theme: dark or light as the system says, or the sunlight theme (docs/06 §3): black
 * on white, type one step larger and heavier, a black outline on every control, shorter
 * animations. Nothing in the app is translucent or casts a shadow in any theme.
 */
@Composable
fun GoonersPayTheme(sunlight: Boolean = false, content: @Composable () -> Unit) {
    val dark = !sunlight && isSystemInDarkTheme()
    val s = when {
        sunlight -> Themes.Sunlight
        dark -> Themes.Dark
        else -> Themes.Light
    }
    val density = LocalDensity.current
    CompositionLocalProvider(
        LocalSemantic provides s,
        LocalSunlight provides sunlight,
        LocalDensity provides if (sunlight) Density(density.density, density.fontScale * SUNLIGHT_FONT_STEP) else density,
    ) {
        MaterialTheme(colorScheme = scheme(s, dark), typography = if (sunlight) sunlitType else type, shapes = shapes, content = content)
    }
}
