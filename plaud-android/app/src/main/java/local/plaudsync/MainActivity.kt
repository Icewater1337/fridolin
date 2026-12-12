package local.plaudsync

import android.Manifest
import android.app.Activity
import android.app.AlertDialog
import android.content.Context
import android.content.Intent
import android.content.pm.PackageManager
import android.net.Uri
import android.os.Bundle
import android.provider.MediaStore
import android.webkit.ValueCallback
import android.widget.Toast
import androidx.core.content.FileProvider
import androidx.core.content.IntentCompat
import java.io.File
import android.view.Gravity
import android.view.View
import android.webkit.CookieManager
import android.webkit.PermissionRequest
import android.webkit.WebChromeClient
import android.webkit.WebResourceError
import android.webkit.WebResourceRequest
import android.webkit.WebView
import android.webkit.WebViewClient
import android.widget.EditText
import android.widget.FrameLayout
import android.widget.LinearLayout
import android.widget.ScrollView
import android.widget.TextView

/**
 * The Fridolin app: Fridolin's web app (/app/ on the core: Chat, Runs, Questions; docs/APP.md)
 * full-screen in a WebView, with the dashboard's session sign-in. The web app's NotePin tab, shown
 * only in here, talks to the app through [NotePinBridge]; the NotePin's sync goes on in
 * [SyncService] as before.
 * Until the app knows the core's address it asks for the sign-in link `!dashboard` sends.
 */
class MainActivity : Activity() {

    private lateinit var root: FrameLayout
    private var web: WebView? = null
    private var origin: String? = null
    /** The WebView's current address, read by [NotePinBridge] off the UI thread. */
    @Volatile private var pageUrl: String? = null
    private var micRequest: PermissionRequest? = null
    private lateinit var updateBanner: TextView
    /** The web app's file input, waiting for the person to choose (a picture, a file, the camera). */
    private var chooser: ValueCallback<Array<Uri>>? = null
    private var cameraFile: File? = null

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        AppLog.init(this)
        root = FrameLayout(this).apply { setBackgroundColor(Midnight.BG) }
        setContentView(root)
        Midnight.edgeToEdge(this, root)
        updateBanner = Midnight.body(this, "New version available · open NotePin to install", size = 13f).apply {
            setBackgroundColor(Midnight.VIOLET)
            gravity = Gravity.CENTER
            val p = Midnight.dp(context, 10)
            setPadding(p, p, p, p)
            visibility = View.GONE
            setOnClickListener { openNotePin() }
        }
        origin = savedOrigin(this)
        // Only a fresh start handles the intent's link: a recreated activity (rotation, theme) gets
        // the same intent again, and its code is used already.
        val link = if (savedInstanceState == null) linkOf(intent) else null
        val o = origin
        when {
            o != null -> showWeb(AppLink(o, null).url(tabOf(intent)))
            else -> {
                showConnect(null)
                if (savedInstanceState == null && tabOf(intent) == "notepin") openPlaud()
            }
        }
        if (link != null) {
            offer(link)
            setIntent(Intent(Intent.ACTION_MAIN))
        }
        if (savedInstanceState == null) shareFiles(intent)
        // Notifications for the NotePin's service and, later, for questions.
        if (checkSelfPermission(Manifest.permission.POST_NOTIFICATIONS) != PackageManager.PERMISSION_GRANTED) {
            requestPermissions(arrayOf(Manifest.permission.POST_NOTIFICATIONS), REQ_NOTIFY)
        }
    }

    override fun onNewIntent(intent: Intent) {
        super.onNewIntent(intent)
        val link = linkOf(intent)
        val o = origin
        if (shareFiles(intent)) return
        when {
            link != null -> offer(link)
            o == null && tabOf(intent) == "notepin" -> openPlaud()
            o != null && intent.hasExtra(EXTRA_TAB) -> web?.loadUrl(AppLink(o, null).url(tabOf(intent))) ?: showWeb(AppLink(o, null).url(tabOf(intent)))
            // The offline page is up: opening the app again tries the saved address again.
            o != null && web == null && intent.action == Intent.ACTION_MAIN -> showWeb(AppLink(o, null).url(tabOf(intent)))
        }
        // A link is offered once: the activity's intent must not hand its code out again.
        if (link != null) setIntent(Intent(Intent.ACTION_MAIN))
    }

    override fun onResume() {
        super.onResume()
        // As the Plaud screen did when it was the app: opening the app checks in with the pin and
        // for an update (docs/PLAUD.md, "Updates"), and lets the update ask to install.
        Updater.foreground = true
        if (bleAllowed()) SyncService.checkIn(this, Trigger.OPENED)
        updateBanner.visibility = if (Fridolin.enabled && Updater.available(this) > 0) View.VISIBLE else View.GONE
        web?.onResume()
        QuestionWatch.schedule(this)
    }

    override fun onPause() {
        Updater.foreground = false
        keepBinding()
        web?.onPause()
        CookieManager.getInstance().flush() // the session cookie outlives the process
        super.onPause()
    }

    override fun onDestroy() {
        web?.destroy()
        super.onDestroy()
    }

    @Deprecated("Deprecated in Java")
    override fun onBackPressed() {
        val w = web
        if (w != null && w.canGoBack()) w.goBack() else super.onBackPressed()
    }

    @Deprecated("Deprecated in Java")
    override fun onActivityResult(requestCode: Int, resultCode: Int, data: Intent?) {
        if (requestCode != REQ_FILES) return super.onActivityResult(requestCode, resultCode, data)
        val cb = chooser ?: return
        chooser = null
        val photo = cameraFile?.takeIf { it.length() > 0 }
        val picked: Array<Uri>? = when {
            resultCode != RESULT_OK -> null
            // The camera's picture is in the file we named; the gallery and files give their own.
            data?.data == null && data?.clipData == null -> photo?.let { arrayOf(FileProvider.getUriForFile(this, "$packageName.logs", it)) }
            else -> WebChromeClient.FileChooserParams.parseResult(resultCode, data)
        }
        cameraFile = null
        cb.onReceiveValue(picked)
    }

    /**
     * A picture or file shared to the app (the share sheet) goes to the chat as a message, as the
     * web app's paperclip sends one. Returns whether [intent] carried files.
     */
    private fun shareFiles(intent: Intent?): Boolean {
        val uris = sharedUris(intent)
        if (uris.isEmpty()) return false
        val o = origin
        if (o == null) {
            Toast.makeText(this, "Connect to Fridolin first, then share again.", Toast.LENGTH_LONG).show()
            return true
        }
        val caption = intent?.getStringExtra(Intent.EXTRA_TEXT)
        Toast.makeText(this, "Sending to Fridolin…", Toast.LENGTH_SHORT).show()
        val app = applicationContext
        Thread {
            val problem = Attach.send(app, o, uris, caption)
            runOnUiThread {
                Toast.makeText(this, problem ?: "Sent to Fridolin.", Toast.LENGTH_LONG).show()
                if (problem == null) web?.evaluateJavascript("location.hash='#chat'", null)
            }
        }.start()
        return true
    }

    override fun onRequestPermissionsResult(requestCode: Int, permissions: Array<out String>, grantResults: IntArray) {
        if (requestCode == NotePin.REQ_PERMISSIONS) return NotePin.startIfAllowed(this)
        if (requestCode != REQ_MIC) return
        val req = micRequest ?: return
        micRequest = null
        if (grantResults.firstOrNull() == PackageManager.PERMISSION_GRANTED) req.grant(arrayOf(PermissionRequest.RESOURCE_AUDIO_CAPTURE)) else req.deny()
    }

    private fun bleAllowed() = arrayOf(Manifest.permission.BLUETOOTH_SCAN, Manifest.permission.BLUETOOTH_CONNECT)
        .all { checkSelfPermission(it) == PackageManager.PERMISSION_GRANTED }

    /** Hands the web app's session binding to [QuestionWatch], which asks for questions as the web app. */
    private fun keepBinding() {
        web?.evaluateJavascript(BINDING_JS) { QuestionWatch.keepBinding(applicationContext, Questions.jsString(it)) }
    }

    private fun openPlaud() = startActivity(Intent(this, PlaudActivity::class.java))

    /** The web app's NotePin tab; the native screen when no web app with that tab is up. */
    private fun openNotePin() {
        val w = web ?: return openPlaud()
        w.evaluateJavascript(NOTEPIN_JS) { if (it != "true") openPlaud() }
    }

    /**
     * A link another app handed in: signs in at once on the address the app already uses, but asks
     * before moving the app to another one, so that no app can quietly point it elsewhere.
     */
    private fun offer(link: AppLink) {
        val o = origin
        if (o == null || o == link.origin) return open(link)
        AlertDialog.Builder(this, R.style.Theme_Fridolin_Dialog)
            .setTitle("Change Fridolin's address?")
            .setMessage("The app opens Fridolin at $o. Open it at ${link.origin} from now on?")
            .setPositiveButton("Change") { _, _ -> open(link) }
            .setNegativeButton("Keep", null)
            .show()
    }

    /** Keeps the link's origin and opens the web app there, signing in with its code. */
    private fun open(link: AppLink) {
        origin = link.origin
        getSharedPreferences(PREFS, Context.MODE_PRIVATE).edit().putString(KEY_ORIGIN, link.origin).apply()
        AppLog.i("web app address set")
        val w = web
        if (w != null) w.loadUrl(link.url()) else showWeb(link.url())
    }

    private fun showWeb(url: String) {
        root.removeAllViews()
        val w = WebView(this)
        web = w
        w.setBackgroundColor(Midnight.BG)
        w.settings.apply {
            javaScriptEnabled = true
            domStorageEnabled = true // the session's binding lives in localStorage (web/assets/app/api.js)
            mediaPlaybackRequiresUserGesture = true
            allowFileAccess = false
            allowContentAccess = false
            // The web app shows its Plaud tab only in here (web/assets/pwa/model.js, inAndroidApp).
            userAgentString = "$userAgentString FridolinAndroid/${Updater.own(this@MainActivity).name}"
        }
        CookieManager.getInstance().setAcceptCookie(true)
        pageUrl = null
        w.addJavascriptInterface(NotePinBridge(this) {
            val o = origin
            o != null && AppLink.sameOrigin(pageUrl, o)
        }, "FridolinNotePin")
        w.webViewClient = object : WebViewClient() {
            override fun shouldOverrideUrlLoading(view: WebView, request: WebResourceRequest): Boolean {
                val u = request.url
                if (u.scheme == "fridolin-app") {
                    if (u.host == "plaud") openPlaud()
                    return true
                }
                val o = origin ?: return true
                if (AppLink.sameOrigin(u.toString(), o)) return false
                // Links out (a pull request, a run's page) open in the browser, never in here.
                runCatching { startActivity(Intent(Intent.ACTION_VIEW, u).addCategory(Intent.CATEGORY_BROWSABLE)) }
                return true
            }

            override fun doUpdateVisitedHistory(view: WebView, url: String?, isReload: Boolean) {
                pageUrl = url
            }

            override fun onPageStarted(view: WebView, url: String?, favicon: android.graphics.Bitmap?) {
                pageUrl = url
            }

            override fun onPageFinished(view: WebView, url: String?) {
                keepBinding()
            }

            override fun onReceivedError(view: WebView, request: WebResourceRequest, error: WebResourceError) {
                // The service worker shows the cached app when it can; this is when it could not.
                // Posted: the WebView must not be destroyed inside its own callback.
                if (request.isForMainFrame) root.post { showOffline(request.url.toString(), error.description?.toString()) }
            }
        }
        w.webChromeClient = object : WebChromeClient() {
            override fun onPermissionRequest(request: PermissionRequest) {
                // The microphone for voice notes, to the web app's own origin only.
                val o = origin
                val wantsMic = PermissionRequest.RESOURCE_AUDIO_CAPTURE in request.resources
                if (o == null || !wantsMic || !AppLink.sameOrigin(request.origin.toString(), o)) return request.deny()
                if (checkSelfPermission(Manifest.permission.RECORD_AUDIO) == PackageManager.PERMISSION_GRANTED) {
                    request.grant(arrayOf(PermissionRequest.RESOURCE_AUDIO_CAPTURE))
                } else {
                    micRequest?.deny()
                    micRequest = request
                    requestPermissions(arrayOf(Manifest.permission.RECORD_AUDIO), REQ_MIC)
                }
            }

            // The web app's paperclip: a picture from the gallery, the camera, or any file.
            override fun onShowFileChooser(view: WebView, callback: ValueCallback<Array<Uri>>, params: WebChromeClient.FileChooserParams): Boolean {
                val o = origin
                if (o == null || !AppLink.sameOrigin(view.url, o)) { callback.onReceiveValue(null); return true }
                chooser?.onReceiveValue(null)
                chooser = callback
                val pick = params.createIntent().putExtra(Intent.EXTRA_ALLOW_MULTIPLE, true)
                val file = File(File(cacheDir, "shared").apply { mkdirs() }, "camera-${System.currentTimeMillis()}.jpg")
                cameraFile = file
                val camera = Intent(MediaStore.ACTION_IMAGE_CAPTURE)
                    .putExtra(MediaStore.EXTRA_OUTPUT, FileProvider.getUriForFile(this@MainActivity, "$packageName.logs", file))
                    .addFlags(Intent.FLAG_GRANT_WRITE_URI_PERMISSION or Intent.FLAG_GRANT_READ_URI_PERMISSION)
                val ask = Intent.createChooser(pick, "Attach").putExtra(Intent.EXTRA_INITIAL_INTENTS, arrayOf(camera))
                return try {
                    startActivityForResult(ask, REQ_FILES)
                    true
                } catch (e: Exception) {
                    chooser = null
                    callback.onReceiveValue(null)
                    true
                }
            }

            override fun onPermissionRequestCanceled(request: PermissionRequest) {
                if (micRequest == request) micRequest = null
            }
        }
        root.addView(w, FrameLayout.LayoutParams(FrameLayout.LayoutParams.MATCH_PARENT, FrameLayout.LayoutParams.MATCH_PARENT))
        root.addView(updateBanner.also { (it.parent as? FrameLayout)?.removeView(it) },
            FrameLayout.LayoutParams(FrameLayout.LayoutParams.MATCH_PARENT, FrameLayout.LayoutParams.WRAP_CONTENT, Gravity.TOP))
        w.loadUrl(url)
    }

    /** Fridolin cannot be reached (Tailscale off, the core moving): say so in Midnight, not Android's error page. */
    private fun showOffline(url: String, why: String?) {
        val retry = Midnight.primary(this, "Try again") { showWeb(url) }
        page(
            Midnight.title(this, "Fridolin cannot be reached", 20f),
            Midnight.body(this, "Is Tailscale on? The app reaches Fridolin over your tailnet." + (why?.let { "\n\n$it" } ?: ""), muted = true),
            retry,
            Midnight.ghost(this, "Change address") { showConnect(null) },
            Midnight.ghost(this, "NotePin") { openPlaud() },
        )
    }

    /** Asks for the sign-in link `!dashboard` sends, which says where the core is. */
    private fun showConnect(error: String?) {
        val input = Midnight.field(EditText(this)).apply {
            hint = "https://…/#login=…"
            isSingleLine = true
        }
        val msg = Midnight.body(this, error ?: "", size = 13f).apply {
            setTextColor(Midnight.BAD)
            visibility = if (error == null) View.GONE else View.VISIBLE
        }
        page(
            Midnight.title(this, "Connect to Fridolin", 20f),
            Midnight.body(this, "Send !dashboard to Fridolin in WhatsApp. Share the tailnet link it sends to this app " +
                "(Share → Fridolin), or paste it here. Tailscale must be on.", muted = true),
            input,
            msg,
            Midnight.primary(this, "Connect") {
                val link = AppLink.parse(input.text.toString())
                if (link == null) {
                    msg.text = "That is not a link. Paste the whole link, starting with https://"
                    msg.visibility = View.VISIBLE
                } else {
                    open(link)
                }
            },
            Midnight.ghost(this, "NotePin") { openPlaud() },
        )
    }

    /** A native page in the web app's look: the brand, then a card with [children]. */
    private fun page(vararg children: View) {
        web?.destroy()
        web = null
        root.removeAllViews()
        val pad = Midnight.dp(this, 20)
        val column = LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL
            setPadding(pad, pad * 3, pad, pad)
            addView(Midnight.brand(this@MainActivity, size = 34f).apply { setPadding(0, 0, 0, pad) })
            addView(Midnight.card(this@MainActivity, *children))
        }
        root.addView(ScrollView(this).apply { addView(column) })
        root.addView(updateBanner.also { (it.parent as? FrameLayout)?.removeView(it) },
            FrameLayout.LayoutParams(FrameLayout.LayoutParams.MATCH_PARENT, FrameLayout.LayoutParams.WRAP_CONTENT, Gravity.TOP))
    }

    companion object {
        private const val PREFS = "app_web"
        private const val KEY_ORIGIN = "origin"
        private const val REQ_MIC = 2
        private const val REQ_NOTIFY = 3
        private const val REQ_FILES = 4
        // Switches the web app to its NotePin tab (web/assets/pwa/main.js); false where it has none.
        private const val NOTEPIN_JS = "(function(){if(!document.querySelector('a.tab[data-tab=\"notepin\"]'))return false;location.hash='#notepin';return true})()"
        // The key web/assets/app/api.js keeps the session's binding under.
        private const val BINDING_JS = "(function(){try{return localStorage.getItem('fridolin.session')}catch(e){return null}})()"
        /** The web app's tab to open (chat, runs, questions, notepin), for a notification. */
        const val EXTRA_TAB = "tab"

        fun savedOrigin(ctx: Context): String? =
            ctx.getSharedPreferences(PREFS, Context.MODE_PRIVATE).getString(KEY_ORIGIN, null)

        /** A sign-in link handed to the app: shared as text, or opened as a link. */
        private fun linkOf(intent: Intent?): AppLink? = when (intent?.action) {
            Intent.ACTION_SEND -> AppLink.parse(intent.getStringExtra(Intent.EXTRA_TEXT))
            Intent.ACTION_VIEW -> AppLink.parse(intent.dataString)
            else -> null
        }

        /** The files a share carries (one, or several), the core refuses more than [Attach.MAX_FILES]. */
        private fun sharedUris(intent: Intent?): List<Uri> = when (intent?.action) {
            Intent.ACTION_SEND -> listOfNotNull(IntentCompat.getParcelableExtra(intent, Intent.EXTRA_STREAM, Uri::class.java))
            Intent.ACTION_SEND_MULTIPLE -> IntentCompat.getParcelableArrayListExtra(intent, Intent.EXTRA_STREAM, Uri::class.java).orEmpty()
            else -> emptyList()
        }

        private fun tabOf(intent: Intent?) =
            intent?.getStringExtra(EXTRA_TAB)?.takeIf { it in setOf("chat", "runs", "questions", "notepin") } ?: "chat"
    }
}
