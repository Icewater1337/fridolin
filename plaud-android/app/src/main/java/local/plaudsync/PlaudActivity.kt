package local.plaudsync

import android.app.Activity
import android.content.Intent
import android.graphics.Typeface
import android.os.Bundle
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

/**
 * The native NotePin screen: status, the NotePin's settings, voice mode, updates and the log, in
 * Midnight. The web app's NotePin tab shows the same inside the web app ([NotePinBridge]); this
 * one is for the offline and connect pages, the sync notification without a web app, and the
 * fridolin-app://plaud link of web apps from before that tab. The work is in [NotePin].
 */
class PlaudActivity : Activity() {

    private lateinit var statusView: TextView
    private lateinit var logView: TextView
    private lateinit var allowUpdates: Button
    private lateinit var installUpdate: Button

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
            NotePin.setVoice(this, it)
            showVoice(it)
            render()
        }
        showVoice(VoicePrefs.enabled(this))

        val sensitive = switch("More sensitive: hears \u201cHey Frido\u201d more readily, and more that was not", ListenPrefs.sensitive(this)) {
            ListenPrefs.setSensitive(this, it)
            ListenService.restart(this)
        }
        val headset = switch("Use a connected Bluetooth headset's microphone", ListenPrefs.headset(this)) {
            ListenPrefs.setHeadset(this, it)
            ListenService.restart(this)
        }
        val conversation = switch("Conversation: answers are spoken as they are written, it listens on for a follow-up, and talking over an answer stops it", ListenPrefs.conversation(this)) {
            ListenPrefs.setConversation(this, it)
        }
        val listen = switch("Always listening: say \u201cHey Frido\u201d, and what you say next goes to Fridolin", ListenPrefs.enabled(this)) {
            ListenService.setEnabled(this, it)
            render()
        }
        val listenNote = Midnight.body(ctx, muted = true, size = 12f).apply {
            setPadding(0, Midnight.dp(ctx, 8), 0, 0)
            text = LISTEN_NOTE
        }

        statusView = Midnight.body(ctx)
        // Android lets the app install Fridolin's builds only once this is allowed (Updater.kt).
        allowUpdates = button("Allow app updates") { startActivity(Updater.allowIntent(this)) }
        installUpdate = Midnight.primary(ctx, "Install update") { NotePin.installUpdate(this) }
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
            if (Fridolin.enabled) addView(Midnight.card(ctx, Midnight.title(ctx, "Always listening"), listen, sensitive, headset, conversation, listenNote))
            addView(Midnight.card(ctx, syncSetting(),
                Midnight.primary(ctx, "Fetch from NotePin now") { NotePin.fetchNow(this@PlaudActivity) }))
            if (Fridolin.enabled) addView(Midnight.card(ctx, audioSetting()))
            addView(Midnight.card(ctx, Midnight.title(ctx, "Phone and pin"),
                button("Pair NotePin") { SyncService.start(this@PlaudActivity, SyncService.ACTION_PAIR) },
                button("Allow running in background") { NotePin.askBatteryExemption(this@PlaudActivity) },
                allowUpdates,
                button("Share log") { NotePin.shareLog(this@PlaudActivity) },
                button("Unpair (give back to Plaud app)") { NotePin.confirmUnpair(this@PlaudActivity) }))
            addView(Midnight.card(ctx, Midnight.title(ctx, "Log"), logView))
        }
        val scroll = ScrollView(ctx).apply { setBackgroundColor(Midnight.BG); addView(content) }
        setContentView(scroll)
        Midnight.edgeToEdge(this, scroll)
        NotePin.askPermissions(this)
    }

    override fun onRequestPermissionsResult(requestCode: Int, permissions: Array<out String>, grantResults: IntArray) {
        if (requestCode == ListenService.REQ_PERMISSIONS) ListenService.startIfOn(this) else NotePin.startIfAllowed(this)
        render()
    }

    override fun onResume() {
        super.onResume()
        Updater.foreground = true
        AppLog.onChange = { runOnUiThread { render() } }
        if (bleAllowed()) SyncService.checkIn(this, Trigger.OPENED)
        ListenService.startIfOn(this)
        render()
    }

    override fun onPause() {
        Updater.foreground = false
        AppLog.onChange = null
        super.onPause()
    }

    private fun bleAllowed() = NotePin.bleAllowed(this)

    companion object {
        /** What always listening costs and does, as the web app's NotePin tab says it too (web/assets/pwa/notepin.js). */
        const val LISTEN_NOTE = "Nothing leaves the phone before the wake word: it is heard on the phone, offline. " +
            "After a short tone, say what you want; a pause of a second and a half ends it (at most five minutes), " +
            "with a second tone. Fridolin answers it as a question and the phone reads the answer aloud. " +
            "Listening keeps the microphone open: it costs some battery, and with a Bluetooth headset the headset is " +
            "in call mode (on classic Bluetooth, music plays in call quality meanwhile). After a reboot, open the app to resume. " +
            "In a conversation, what you say streams to ElevenLabs through Fridolin's account while you speak; it ends after " +
            "eight seconds without a follow-up, on \u201cstop\u201d or \u201ctsch\u00fcss\u201d, or with End in the notification. " +
            "A yes or no to an approval still needs \u201cHey Frido\u201d first."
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
            NotePin.setMode(this, modes[id - 100].first)
            showMinutes()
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
        NotePin.setSeconds(this, n)
        field.setText(SyncPrefs.seconds(this).toString())
    }

    private fun render() {
        statusView.text = NotePin.status(this)
        installUpdate.visibility = if (NotePin.updateReady(this)) View.VISIBLE else View.GONE
        allowUpdates.visibility = if (Updater.allowed(this)) View.GONE else View.VISIBLE
        logView.text = NotePin.log()
    }
}
