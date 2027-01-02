package local.plaudsync

import android.Manifest
import android.app.Activity
import android.app.AlertDialog
import android.content.ClipData
import android.content.Context
import android.content.Intent
import android.content.pm.PackageManager
import android.net.Uri
import android.os.PowerManager
import android.provider.Settings
import android.webkit.JavascriptInterface
import android.widget.Toast
import androidx.core.content.FileProvider
import org.json.JSONObject
import java.io.File

/**
 * What the NotePin screen shows and does, shared by the web app's NotePin tab ([NotePinBridge])
 * and [PlaudActivity], the native screen the offline and connect pages open. The work itself
 * happens in [SyncService].
 */
object NotePin {
    private val BLE = arrayOf(Manifest.permission.BLUETOOTH_SCAN, Manifest.permission.BLUETOOTH_CONNECT)
    const val REQ_PERMISSIONS = 5

    fun bleAllowed(ctx: Context) = BLE.all { ctx.checkSelfPermission(it) == PackageManager.PERMISSION_GRANTED }

    /** Asks for Nearby devices and notifications; the activity's result starts the service ([startIfAllowed]). */
    fun askPermissions(a: Activity) {
        val missing = (BLE + Manifest.permission.POST_NOTIFICATIONS).filter { a.checkSelfPermission(it) != PackageManager.PERMISSION_GRANTED }
        if (missing.isEmpty()) startIfAllowed(a) else a.requestPermissions(missing.toTypedArray(), REQ_PERMISSIONS)
    }

    fun startIfAllowed(ctx: Context) {
        if (bleAllowed(ctx)) SyncService.start(ctx)
    }

    /** The status lines; [updates]: with the app's version and update lines (the web app shows those in Settings). */
    fun status(ctx: Context, updates: Boolean = true): String = buildString {
        val unrestricted = ctx.getSystemService(PowerManager::class.java).isIgnoringBatteryOptimizations(ctx.packageName)
        appendLine(if (bleAllowed(ctx)) SyncService.status else "Bluetooth permission missing: allow 'Nearby devices'")
        SyncPrefs.battery(ctx)?.let { b ->
            val at = java.text.SimpleDateFormat("dd.MM. HH:mm", java.util.Locale.getDefault()).format(java.util.Date(b.at))
            appendLine("NotePin battery: ${b.level}%${if (b.charging == true) ", charging" else ""} (at $at)")
        }
        appendLine("Background: ${if (unrestricted) "allowed" else "NOT allowed, tap Allow running in background"}")
        appendLine("Transcripts: ${if (BuildConfig.API_KEY.isEmpty()) "off (no api_key in build)" else "on"}")
        if (Fridolin.enabled) {
            val waiting = File(ctx.filesDir, "outbox").list()?.size ?: 0
            appendLine("Fridolin: ${if (Fridolin.device(ctx) == null) "not paired yet" else "paired"}" +
                if (waiting > 0) ", $waiting transcript(s) waiting to be sent" else "")
        }
        if (Fridolin.enabled && VoicePrefs.enabled(ctx)) appendLine("Voice mode: on")
        if (Fridolin.enabled && ListenPrefs.enabled(ctx)) {
            val waiting = WakeOutbox.waiting(ctx)
            appendLine("Always listening: ${ListenService.status}" + if (waiting > 0) ", $waiting recording(s) waiting to be sent" else "")
        }
        if (updates) appendLine("App: ${Updater.own(ctx).run { "$name ($code)" }}")
        if (updates && Fridolin.enabled) {
            Updater.available(ctx).takeIf { it > 0 }?.let { appendLine("New version available: build $it, tap Install update") }
            Updater.describe(ctx)?.let { appendLine(it) }
            if (!Updater.allowed(ctx)) appendLine("App updates: NOT allowed, tap Allow app updates")
        }
        append("Files: Documents/PlaudSync")
    }

    fun updateReady(ctx: Context) = Fridolin.enabled && Updater.available(ctx) > 0

    fun log() = AppLog.tail(200).asReversed().joinToString("\n")

    fun setVoice(ctx: Context, on: Boolean) {
        VoicePrefs.setEnabled(ctx, on)
        AppLog.i(if (on) "voice mode on" else "voice mode off")
        if (bleAllowed(ctx)) {
            SyncService.start(ctx, SyncService.ACTION_REFRESH)
            SyncService.checkIn(ctx, Trigger.SETTINGS) // voice mode checks in more often
        }
    }

    fun setMode(ctx: Context, mode: SyncMode) {
        if (mode == SyncPrefs.mode(ctx)) return
        SyncPrefs.setMode(ctx, mode)
        if (bleAllowed(ctx)) SyncService.checkIn(ctx, Trigger.SETTINGS)
    }

    fun setSeconds(ctx: Context, n: Int) {
        val before = SyncPrefs.seconds(ctx)
        SyncPrefs.setSeconds(ctx, n)
        if (SyncPrefs.seconds(ctx) != before && bleAllowed(ctx)) SyncService.checkIn(ctx, Trigger.SETTINGS)
    }

    fun fetchNow(ctx: Context) {
        if (bleAllowed(ctx)) SyncService.checkIn(ctx, Trigger.SYNC_NOW)
    }

    // Updates install only on this tap; nothing in the background does (Updater.kt).
    fun installUpdate(a: Activity) {
        SyncService.installUpdate(a)
        Toast.makeText(a, "Installing now", Toast.LENGTH_SHORT).show()
    }

    fun askBatteryExemption(a: Activity) {
        if (a.getSystemService(PowerManager::class.java).isIgnoringBatteryOptimizations(a.packageName)) return
        a.startActivity(Intent(Settings.ACTION_REQUEST_IGNORE_BATTERY_OPTIMIZATIONS, Uri.parse("package:${a.packageName}")))
    }

    /**
     * The whole log as a file. As EXTRA_TEXT it was cut off by the receiving app (the 27.11 share
     * ended mid-line and lost the newest hours), and a text is cut at its end, where the news is.
     */
    fun shareLog(a: Activity) {
        val copy = File(a.cacheDir, "shared/plaud-sync-log.txt")
        if (!AppLog.copyTo(copy)) return Toast.makeText(a, "No log yet", Toast.LENGTH_SHORT).show()
        val uri = FileProvider.getUriForFile(a, "${a.packageName}.logs", copy)
        val send = Intent(Intent.ACTION_SEND).setType("text/plain")
            .putExtra(Intent.EXTRA_STREAM, uri)
            .addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION)
        send.clipData = ClipData.newRawUri("log", uri)
        a.startActivity(Intent.createChooser(send, "Share log"))
    }

    fun confirmUnpair(a: Activity) {
        AlertDialog.Builder(a, R.style.Theme_Fridolin_Dialog)
            .setMessage("Unbind the NotePin from this app so it can be added to the Plaud app again? Keep it close by: the app connects to it first.")
            .setPositiveButton("Unpair") { _, _ -> SyncService.start(a, SyncService.ACTION_UNPAIR) }
            .setNegativeButton("Cancel", null)
            .show()
    }
}

/**
 * The web app's NotePin tab (web/assets/pwa/notepin.js) reaches the app through this, as
 * `window.FridolinNotePin`. Answers only while the WebView shows Fridolin's own address
 * ([trusted]): the interface is there for every page the WebView loads.
 */
class NotePinBridge(private val activity: Activity, private val trusted: () -> Boolean) {

    /** Everything the tab shows, as JSON; "null" for a page that is not Fridolin's. */
    @JavascriptInterface
    fun state(): String {
        if (!trusted()) return "null"
        val ctx = activity
        return JSONObject()
            .put("status", NotePin.status(ctx, updates = false))
            .put("log", NotePin.log())
            .put("fridolin", Fridolin.enabled)
            .put("voice", VoicePrefs.enabled(ctx))
            .put("speakLocked", VoicePrefs.speakLocked(ctx))
            .put("listen", ListenPrefs.enabled(ctx))
            .put("listenSensitive", ListenPrefs.sensitive(ctx))
            .put("listenHeadset", ListenPrefs.headset(ctx))
            .put("listenConversation", ListenPrefs.conversation(ctx))
            .put("mode", SyncPrefs.mode(ctx).key)
            .put("seconds", SyncPrefs.seconds(ctx))
            .put("minSeconds", SyncPolicy.MIN_SECONDS)
            .put("maxSeconds", SyncPolicy.MAX_SECONDS)
            .put("smartMinutes", SyncPolicy.SMART_MINUTES)
            .put("voiceMinutes", SyncPolicy.VOICE_MINUTES)
            .put("audioMinutes", SyncPrefs.audioMinutes(ctx))
            .put("maxAudioMinutes", SyncPolicy.MAX_AUDIO_MINUTES)
            .toString()
    }

    /** The app's version and its update, as JSON, for the web app's Settings; "null" for a page that is not Fridolin's. */
    @JavascriptInterface
    fun updates(): String {
        if (!trusted()) return "null"
        val ctx = activity
        val own = Updater.own(ctx)
        return JSONObject()
            .put("fridolin", Fridolin.enabled) // only builds that talk to Fridolin get its updates
            .put("version", own.name)
            .put("build", own.code)
            .put("available", if (Fridolin.enabled) Updater.available(ctx) else 0L)
            .put("status", Updater.describe(ctx) ?: "")
            .put("allowed", Updater.allowed(ctx))
            .toString()
    }

    /**
     * Does [name] (with [value] for a setting). Settings are saved before this returns, so the
     * tab's next [state] shows them; what opens a dialog or an activity runs on the UI thread.
     */
    @JavascriptInterface
    fun act(name: String, value: String) {
        if (!trusted()) return
        val a = activity
        when (name) {
            "voice" -> NotePin.setVoice(a, value == "true")
            "speakLocked" -> VoicePrefs.setSpeakLocked(a, value == "true")
            "listenSensitive" -> { ListenPrefs.setSensitive(a, value == "true"); ListenService.restart(a) }
            "listenHeadset" -> { ListenPrefs.setHeadset(a, value == "true"); ListenService.restart(a) }
            "listenConversation" -> ListenPrefs.setConversation(a, value == "true")
            "mode" -> NotePin.setMode(a, SyncMode.of(value))
            "seconds" -> value.toIntOrNull()?.let { NotePin.setSeconds(a, it) }
            "audioMinutes" -> value.toIntOrNull()?.let { SyncPrefs.setAudioMinutes(a, it) }
            "fetch" -> NotePin.fetchNow(a)
            "pair" -> SyncService.start(a, SyncService.ACTION_PAIR)
            else -> a.runOnUiThread {
                when (name) {
                    "permissions" -> NotePin.askPermissions(a)
                    // It may ask for the microphone, which needs the UI thread.
                    "listen" -> ListenService.setEnabled(a, value == "true")
                    "unpair" -> NotePin.confirmUnpair(a)
                    "background" -> NotePin.askBatteryExemption(a)
                    // Android lets the app install Fridolin's builds only once this is allowed (Updater.kt).
                    "allowUpdates" -> a.startActivity(Updater.allowIntent(a))
                    "install" -> NotePin.installUpdate(a)
                    "shareLog" -> NotePin.shareLog(a)
                    "ask" -> a.startActivity(Intent(a, AskActivity::class.java))
                }
            }
        }
    }
}
