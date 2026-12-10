package local.plaudsync

import android.Manifest
import android.app.Activity
import android.app.AlertDialog
import android.content.ClipData
import android.content.Intent
import android.content.pm.PackageManager
import android.graphics.Typeface
import android.net.Uri
import android.os.Bundle
import android.os.PowerManager
import android.provider.Settings
import android.text.InputType
import android.view.View
import android.widget.Button
import android.widget.EditText
import android.widget.LinearLayout
import android.widget.RadioButton
import android.widget.RadioGroup
import android.widget.ScrollView
import android.widget.Switch
import android.widget.TextView
import android.widget.Toast
import androidx.core.content.FileProvider
import java.io.File

/**
 * The app's Plaud section (the web app's Plaud tab opens it): status, the NotePin's settings, voice
 * mode, updates and the log, in the web app's Midnight look. All the work happens in [SyncService].
 */
class PlaudActivity : Activity() {

    private val blePermissions = arrayOf(Manifest.permission.BLUETOOTH_SCAN, Manifest.permission.BLUETOOTH_CONNECT)
    private lateinit var statusView: TextView
    private lateinit var logView: TextView
    private lateinit var allowUpdates: Button
    private lateinit var installUpdate: Button
    private val own by lazy { Updater.own(this) }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        AppLog.init(this)
        val ctx = this
        fun button(label: String, onClick: () -> Unit) = Midnight.ghost(ctx, label, onClick)
        fun switch(label: String, on: Boolean, onChange: (Boolean) -> Unit) =
            Midnight.tint(Switch(ctx)).apply { text = label; isChecked = on; setOnCheckedChangeListener { _, v -> onChange(v) } }

        // Voice mode needs a build from Fridolin's dashboard: it asks through the site.
        val ask = Midnight.primary(ctx, "Ask Fridolin") { startActivity(Intent(this, AskActivity::class.java)) }
        val speakLocked = switch("Speak answers while the phone is locked", VoicePrefs.speakLocked(this)) {
            VoicePrefs.setSpeakLocked(this, it)
        }
        fun showVoice(on: Boolean) {
            ask.visibility = if (on) android.view.View.VISIBLE else android.view.View.GONE
            speakLocked.visibility = ask.visibility
        }
        val voice = switch("Voice mode: recordings go to Fridolin's voice brain, answers are read aloud", VoicePrefs.enabled(this)) {
            VoicePrefs.setEnabled(this, it)
            AppLog.i(if (it) "voice mode on" else "voice mode off")
            showVoice(it)
            if (bleAllowed()) {
                SyncService.start(this, SyncService.ACTION_REFRESH)
                SyncService.checkIn(this, Trigger.SETTINGS) // voice mode checks in more often
            }
            render()
        }
        showVoice(VoicePrefs.enabled(this))

        statusView = Midnight.body(ctx)
        // Android lets the app install Fridolin's builds only once this is allowed (Updater.kt).
        allowUpdates = button("Allow app updates") { startActivity(Updater.allowIntent(this)) }
        // Updates install only on this tap; nothing in the background does (Updater.kt).
        installUpdate = Midnight.primary(ctx, "Install update") {
            SyncService.installUpdate(this)
            Toast.makeText(this, "Installing now", Toast.LENGTH_SHORT).show()
        }
        logView = Midnight.body(ctx, muted = true, size = 11f).apply { typeface = Typeface.MONOSPACE; setTextIsSelectable(true) }
        val pad = Midnight.dp(ctx, 16)
        val back = Midnight.body(ctx, "\u2039 Fridolin", muted = true, size = 15f).apply {
            setPadding(0, pad / 2, 0, pad / 2)
            contentDescription = "Back to Fridolin"
            setOnClickListener { finish() }
        }
        val content = LinearLayout(ctx).apply {
            orientation = LinearLayout.VERTICAL
            setPadding(pad, pad / 2, pad, pad)
            addView(back)
            addView(Midnight.brand(ctx, "NotePin"))
            addView(Midnight.body(ctx, "Recordings from your Plaud NotePin, synced in the background.", muted = true).apply {
                setPadding(0, 0, 0, pad)
            })
            addView(Midnight.card(ctx, Midnight.title(ctx, "Status"), statusView, installUpdate))
            if (Fridolin.enabled) addView(Midnight.card(ctx, Midnight.title(ctx, "Voice mode"), voice, ask, speakLocked))
            addView(Midnight.card(ctx, syncSetting(),
                Midnight.primary(ctx, "Fetch from NotePin now") { if (bleAllowed()) SyncService.checkIn(this@PlaudActivity, Trigger.SYNC_NOW) }))
            if (Fridolin.enabled) addView(Midnight.card(ctx, audioSetting()))
            addView(Midnight.card(ctx, Midnight.title(ctx, "Phone and pin"),
                button("Pair NotePin") { SyncService.start(this@PlaudActivity, SyncService.ACTION_PAIR) },
                button("Allow running in background") { askBatteryExemption() },
                allowUpdates,
                button("Share log") { shareLog() },
                button("Unpair (give back to Plaud app)") { confirmUnpair() }))
            addView(Midnight.card(ctx, Midnight.title(ctx, "Log"), logView))
        }
        val scroll = ScrollView(ctx).apply { setBackgroundColor(Midnight.BG); addView(content) }
        setContentView(scroll)
        Midnight.edgeToEdge(this, scroll)
        requestPermissions(blePermissions + Manifest.permission.POST_NOTIFICATIONS, 1)
    }

    override fun onRequestPermissionsResult(requestCode: Int, permissions: Array<out String>, grantResults: IntArray) {
        startServiceIfAllowed()
        render()
    }

    override fun onResume() {
        super.onResume()
        Updater.foreground = true
        AppLog.onChange = { runOnUiThread { render() } }
        if (bleAllowed()) SyncService.checkIn(this, Trigger.OPENED)
        render()
    }

    override fun onPause() {
        Updater.foreground = false
        AppLog.onChange = null
        super.onPause()
    }

    private fun bleAllowed() = blePermissions.all { checkSelfPermission(it) == PackageManager.PERMISSION_GRANTED }

    private fun startServiceIfAllowed() {
        if (bleAllowed()) SyncService.start(this)
    }

    /** Sync: instant / smart / every N minutes, with what each costs the pin (docs/PLAUD.md, "The pin's battery"). */
    private fun syncSetting(): View {
        val modes = listOf(
            SyncMode.SMART to "Smart (default): checks in every ${SyncPolicy.SMART_MINUTES} min, and when you open the app, plug in or unlock the phone",
            SyncMode.INTERVAL to "Every N seconds, and when you open the app",
            SyncMode.INSTANT to "Instant: stays connected, recordings arrive seconds after they stop (uses more pin battery)",
        )
        val minutes = Midnight.field(EditText(this)).apply {
            inputType = InputType.TYPE_CLASS_NUMBER
            hint = "Seconds (${SyncPolicy.MIN_SECONDS}–${SyncPolicy.MAX_SECONDS})"
            setText(SyncPrefs.seconds(this@PlaudActivity).toString())
            setOnFocusChangeListener { _, focused -> if (!focused) saveSeconds(this) }
            setOnEditorActionListener { v, _, _ -> saveSeconds(v as EditText); false }
        }
        val group = RadioGroup(this)
        modes.forEachIndexed { i, (mode, label) ->
            group.addView(Midnight.tint(RadioButton(this)).apply { id = 100 + i; text = label; isChecked = SyncPrefs.mode(this@PlaudActivity) == mode })
        }
        fun showMinutes() {
            minutes.visibility = if (SyncPrefs.mode(this) == SyncMode.INTERVAL) View.VISIBLE else View.GONE
        }
        group.setOnCheckedChangeListener { _, id ->
            val mode = modes[id - 100].first
            if (mode == SyncPrefs.mode(this)) return@setOnCheckedChangeListener
            SyncPrefs.setMode(this, mode)
            showMinutes()
            if (bleAllowed()) SyncService.checkIn(this, Trigger.SETTINGS)
        }
        showMinutes()
        val note = Midnight.body(this, muted = true, size = 12f).apply {
            setPadding(0, Midnight.dp(context, 8), 0, 0)
            text = "A connected NotePin cannot sleep, so instant runs its battery down fast. " +
                "Smart and every N seconds connect only to fetch, then let it sleep: a recording can wait on the pin until the " +
                "next check-in. With voice mode on, they check in at least every ${SyncPolicy.VOICE_MINUTES} min; " +
                "Fetch now (here and in the notification) gets a question off the pin at once."
        }
        return LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL
            addView(Midnight.title(this@PlaudActivity, "Sync with the NotePin"))
            addView(group)
            addView(minutes)
            addView(note)
        }
    }

    /** Recordings longer than N minutes also send their audio to Fridolin (docs/PLAUD.md, "Audio"). */
    private fun audioSetting(): View {
        val minutes = Midnight.field(EditText(this)).apply {
            inputType = InputType.TYPE_CLASS_NUMBER
            hint = "Minutes (1–${SyncPolicy.MAX_AUDIO_MINUTES})"
            setText(SyncPrefs.audioMinutes(this@PlaudActivity).toString())
            fun save(field: EditText) {
                field.text.toString().toIntOrNull()?.let { SyncPrefs.setAudioMinutes(this@PlaudActivity, it) }
                field.setText(SyncPrefs.audioMinutes(this@PlaudActivity).toString())
            }
            setOnFocusChangeListener { _, focused -> if (!focused) save(this) }
            setOnEditorActionListener { v, _, _ -> save(v as EditText); false }
        }
        return LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL
            addView(Midnight.title(this@PlaudActivity, "Send the audio too, for recordings longer than (minutes)"))
            addView(minutes)
            addView(Midnight.body(this@PlaudActivity, muted = true, size = 12f).apply {
                setPadding(0, Midnight.dp(context, 8), 0, 0)
                text = "Shorter recordings send the transcript only. If the audio cannot be sent, the transcript still arrives and says so."
            })
        }
    }

    private fun saveSeconds(field: EditText) {
        val n = field.text.toString().toIntOrNull() ?: return field.setText(SyncPrefs.seconds(this).toString())
        val before = SyncPrefs.seconds(this)
        SyncPrefs.setSeconds(this, n)
        field.setText(SyncPrefs.seconds(this).toString())
        if (SyncPrefs.seconds(this) != before && bleAllowed()) SyncService.checkIn(this, Trigger.SETTINGS)
    }

    private fun render() {
        val unrestricted = getSystemService(PowerManager::class.java).isIgnoringBatteryOptimizations(packageName)
        statusView.text = buildString {
            appendLine(if (bleAllowed()) SyncService.status else "Bluetooth permission missing: allow 'Nearby devices'")
            SyncPrefs.battery(this@PlaudActivity)?.let { b ->
                val at = java.text.SimpleDateFormat("dd.MM. HH:mm", java.util.Locale.getDefault()).format(java.util.Date(b.at))
                appendLine("NotePin battery: ${b.level}%${if (b.charging == true) ", charging" else ""} (at $at)")
            }
            appendLine("Background: ${if (unrestricted) "allowed" else "NOT allowed, tap Allow running in background"}")
            appendLine("Transcripts: ${if (BuildConfig.API_KEY.isEmpty()) "off (no api_key in build)" else "on"}")
            if (Fridolin.enabled) {
                val waiting = File(filesDir, "outbox").list()?.size ?: 0
                appendLine("Fridolin: ${if (Fridolin.device(this@PlaudActivity) == null) "not paired yet" else "paired"}" +
                    if (waiting > 0) ", $waiting transcript(s) waiting to be sent" else "")
            }
            if (Fridolin.enabled && VoicePrefs.enabled(this@PlaudActivity)) appendLine("Voice mode: on")
            appendLine("App: ${own.name} (${own.code})")
            if (Fridolin.enabled) {
                Updater.available(this@PlaudActivity).takeIf { it > 0 }?.let { appendLine("New version available: build $it, tap Install update") }
                Updater.describe(this@PlaudActivity)?.let { appendLine(it) }
                if (!Updater.allowed(this@PlaudActivity)) appendLine("App updates: NOT allowed, tap Allow app updates")
            }
            append("Files: Documents/PlaudSync")
        }
        installUpdate.visibility = if (Fridolin.enabled && Updater.available(this) > 0) View.VISIBLE else View.GONE
        allowUpdates.visibility = if (Updater.allowed(this)) View.GONE else View.VISIBLE
        logView.text = AppLog.tail(200).asReversed().joinToString("\n")
    }

    private fun askBatteryExemption() {
        if (getSystemService(PowerManager::class.java).isIgnoringBatteryOptimizations(packageName)) return
        startActivity(Intent(Settings.ACTION_REQUEST_IGNORE_BATTERY_OPTIMIZATIONS, Uri.parse("package:$packageName")))
    }

    /**
     * The whole log as a file. As EXTRA_TEXT it was cut off by the receiving app (the 27.11 share
     * ended mid-line and lost the newest hours), and a text is cut at its end, where the news is.
     */
    private fun shareLog() {
        val copy = File(cacheDir, "shared/plaud-sync-log.txt")
        if (!AppLog.copyTo(copy)) return Toast.makeText(this, "No log yet", Toast.LENGTH_SHORT).show()
        val uri = FileProvider.getUriForFile(this, "$packageName.logs", copy)
        val send = Intent(Intent.ACTION_SEND).setType("text/plain")
            .putExtra(Intent.EXTRA_STREAM, uri)
            .addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION)
        send.clipData = ClipData.newRawUri("log", uri)
        startActivity(Intent.createChooser(send, "Share log"))
    }

    private fun confirmUnpair() {
        AlertDialog.Builder(this, R.style.Theme_Fridolin_Dialog)
            .setMessage("Unbind the NotePin from this app so it can be added to the Plaud app again? Keep it close by: the app connects to it first.")
            .setPositiveButton("Unpair") { _, _ -> SyncService.start(this, SyncService.ACTION_UNPAIR) }
            .setNegativeButton("Cancel", null)
            .show()
    }
}
