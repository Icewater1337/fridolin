package local.plaudsync

import android.app.Activity
import android.content.Context
import android.content.res.ColorStateList
import android.graphics.Color
import android.graphics.Typeface
import android.graphics.drawable.GradientDrawable
import android.graphics.drawable.RippleDrawable
import android.view.Gravity
import android.view.View
import android.view.WindowInsets
import android.widget.Button
import android.widget.CompoundButton
import android.widget.EditText
import android.widget.LinearLayout
import android.widget.TextView

/**
 * The web app's "Midnight" look (web/assets/pwa.css) for the native screens: the same colours,
 * rounded cards and violet-to-pink gradient, built in code like the rest of the app's views.
 */
object Midnight {
    const val BG = 0xFF070814.toInt()
    const val CARD = 0xFF12152E.toInt()
    const val CARD_2 = 0xFF181C3A.toInt()
    const val LINE = 0xFF262B52.toInt()
    const val TEXT = 0xFFE9EAF6.toInt()
    const val MUTED = 0xFF9A9DC0.toInt()
    const val VIOLET = 0xFF7C5CFF.toInt()
    const val PINK = 0xFFFF4FA3.toInt()
    const val OK = 0xFF3DDC97.toInt()
    const val BAD = 0xFFFF6B81.toInt()

    fun dp(ctx: Context, v: Int) = (v * ctx.resources.displayMetrics.density).toInt()

    /**
     * Draws behind the status and navigation bars (the window's background shows there, in
     * Midnight's colour) and pads [root] by the bars, the cutout and the keyboard instead.
     */
    fun edgeToEdge(activity: Activity, root: View) {
        activity.window.setDecorFitsSystemWindows(false)
        activity.window.isNavigationBarContrastEnforced = false
        activity.window.isStatusBarContrastEnforced = false
        root.setOnApplyWindowInsetsListener { v, insets ->
            val i = insets.getInsets(WindowInsets.Type.systemBars() or WindowInsets.Type.displayCutout() or WindowInsets.Type.ime())
            v.setPadding(i.left, i.top, i.right, i.bottom)
            WindowInsets.CONSUMED
        }
    }

    private fun rounded(ctx: Context, color: Int, radius: Int, stroke: Int? = null) = GradientDrawable().apply {
        setColor(color)
        cornerRadius = dp(ctx, radius).toFloat()
        stroke?.let { setStroke(dp(ctx, 1), it) }
    }

    private fun gradient(ctx: Context, radius: Int) =
        GradientDrawable(GradientDrawable.Orientation.TL_BR, intArrayOf(VIOLET, PINK)).apply { cornerRadius = dp(ctx, radius).toFloat() }

    /** A rounded card that holds a section. */
    fun card(ctx: Context, vararg children: View) = LinearLayout(ctx).apply {
        orientation = LinearLayout.VERTICAL
        background = rounded(ctx, CARD, 18, LINE)
        val p = dp(ctx, 16)
        setPadding(p, p, p, p)
        layoutParams = LinearLayout.LayoutParams(LinearLayout.LayoutParams.MATCH_PARENT, LinearLayout.LayoutParams.WRAP_CONTENT)
            .apply { bottomMargin = dp(ctx, 12) }
        children.forEach { addView(it) }
    }

    fun title(ctx: Context, s: String, size: Float = 17f) = TextView(ctx).apply {
        text = s
        textSize = size
        setTextColor(TEXT)
        typeface = Typeface.create("sans-serif-medium", Typeface.NORMAL)
        setPadding(0, 0, 0, dp(ctx, 6))
    }

    fun body(ctx: Context, s: String = "", muted: Boolean = false, size: Float = 14f) = TextView(ctx).apply {
        text = s
        textSize = size
        setTextColor(if (muted) MUTED else TEXT)
        setLineSpacing(0f, 1.25f)
    }

    /** The wordmark in the gradient, as the web app's brand. */
    fun brand(ctx: Context, s: String = "Fridolin", size: Float = 26f) = TextView(ctx).apply {
        text = s
        textSize = size
        typeface = Typeface.create("sans-serif", Typeface.BOLD)
        setTextColor(TEXT)
        addOnLayoutChangeListener { v, _, _, _, _, _, _, _, _ ->
            val tv = v as TextView
            val w = tv.paint.measureText(tv.text.toString())
            if (w > 0 && tv.paint.shader == null) { tv.paint.shader = android.graphics.LinearGradient(0f, 0f, w, 0f, VIOLET, PINK, android.graphics.Shader.TileMode.CLAMP); tv.invalidate() }
        }
    }

    private fun styled(b: Button, primary: Boolean) = b.apply {
        isAllCaps = false
        textSize = 15f
        typeface = Typeface.create("sans-serif-medium", Typeface.NORMAL)
        setTextColor(if (primary) Color.WHITE else TEXT)
        stateListAnimator = null
        val shape = if (primary) gradient(context, 14) else rounded(context, CARD_2, 14, LINE)
        background = RippleDrawable(ColorStateList.valueOf(0x33FFFFFF), shape, null)
        minHeight = dp(context, 48)
        val p = dp(context, 16)
        setPadding(p, 0, p, 0)
        layoutParams = LinearLayout.LayoutParams(LinearLayout.LayoutParams.MATCH_PARENT, LinearLayout.LayoutParams.WRAP_CONTENT)
            .apply { topMargin = dp(context, 8) }
    }

    /** The gradient button: the one thing to do. */
    fun primary(ctx: Context, label: String, onClick: () -> Unit) =
        styled(Button(ctx), true).apply { text = label; setOnClickListener { onClick() } }

    /** A quiet button on a card. */
    fun ghost(ctx: Context, label: String, onClick: () -> Unit) =
        styled(Button(ctx), false).apply { text = label; setOnClickListener { onClick() } }

    /** Switches and radio buttons in the accent colour, with readable text. */
    fun <T : CompoundButton> tint(b: T): T = b.apply {
        setTextColor(TEXT)
        textSize = 14f
        buttonTintList = ColorStateList(arrayOf(intArrayOf(android.R.attr.state_checked), intArrayOf()), intArrayOf(VIOLET, MUTED))
        if (this is android.widget.Switch) {
            thumbTintList = ColorStateList(arrayOf(intArrayOf(android.R.attr.state_checked), intArrayOf()), intArrayOf(PINK, MUTED))
            trackTintList = ColorStateList(arrayOf(intArrayOf(android.R.attr.state_checked), intArrayOf()), intArrayOf(VIOLET, LINE))
        }
        setPadding(dp(context, 4), dp(context, 8), 0, dp(context, 8))
    }

    /** A text field like the web app's: dark, rounded, with a hairline. */
    fun field(e: EditText): EditText = e.apply {
        setTextColor(TEXT)
        setHintTextColor(MUTED)
        textSize = 15f
        background = rounded(context, BG, 12, LINE)
        val p = dp(context, 12)
        setPadding(p, p, p, p)
        gravity = Gravity.CENTER_VERTICAL
        layoutParams = LinearLayout.LayoutParams(LinearLayout.LayoutParams.MATCH_PARENT, LinearLayout.LayoutParams.WRAP_CONTENT)
            .apply { topMargin = dp(context, 8) }
    }
}
