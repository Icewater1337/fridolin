package local.plaudsync

import android.app.AlarmManager
import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent
import android.os.SystemClock
import android.webkit.CookieManager
import java.net.HttpURLConnection
import java.net.URL

/**
 * Notifies the owner of a run's question, since Web Push does not reach a WebView: every
 * [INTERVAL_MS] (an inexact alarm, which Doze may stretch) it asks the core's
 * /api/app/questions with the web app's session, over the tailnet, and notifies each open ask
 * once. Tapping it opens the Questions tab. Nothing leaves the phone and the tailnet.
 */
class QuestionWatch : BroadcastReceiver() {
    override fun onReceive(ctx: Context, intent: Intent) {
        val app = ctx.applicationContext
        val done = goAsync()
        Thread {
            try {
                poll(app)
            } catch (e: Exception) {
                AppLog.i("questions: not checked (${e.javaClass.simpleName})")
            } finally {
                done.finish()
            }
        }.start()
    }

    companion object {
        // shortcut: polls over the tailnet every 15 min, so a question can wait that long (and
        // Tailscale must be on); a push through the site would be instant, if the owner wants it.
        const val INTERVAL_MS = 15 * 60_000L
        private const val PREFS = "app_questions"
        private const val KEY_BINDING = "binding"
        private const val KEY_NOTIFIED = "notified"
        private const val CHANNEL = "questions"
        private const val NOTIFICATION_ID = 40

        /** Checks every [INTERVAL_MS] from now on; again after a reboot or an update (BootReceiver). */
        fun schedule(ctx: Context) {
            val pi = PendingIntent.getBroadcast(ctx, 41, Intent(ctx, QuestionWatch::class.java),
                PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT)
            ctx.getSystemService(AlarmManager::class.java).setInexactRepeating(AlarmManager.ELAPSED_REALTIME_WAKEUP,
                SystemClock.elapsedRealtime() + INTERVAL_MS, INTERVAL_MS, pi)
        }

        /**
         * Keeps the web app's session binding (its localStorage, web/assets/app/api.js), which the
         * bridge wants with the session cookie, so the check can call as the web app does.
         */
        fun keepBinding(ctx: Context, binding: String?) {
            if (binding != null) ctx.getSharedPreferences(PREFS, Context.MODE_PRIVATE).edit().putString(KEY_BINDING, binding).apply()
        }

        /** The kept binding, for [Attach] and the like that call as the web app. */
        fun binding(ctx: Context): String? = ctx.getSharedPreferences(PREFS, Context.MODE_PRIVATE).getString(KEY_BINDING, null)

        private fun poll(ctx: Context) {
            val origin = MainActivity.savedOrigin(ctx) ?: return
            val prefs = ctx.getSharedPreferences(PREFS, Context.MODE_PRIVATE)
            val binding = prefs.getString(KEY_BINDING, null) ?: return
            val cookie = CookieManager.getInstance().getCookie(origin) ?: return
            val conn = URL("$origin/api/app/questions").openConnection() as HttpURLConnection
            val body = try {
                conn.connectTimeout = 15_000
                conn.readTimeout = 15_000
                conn.setRequestProperty("Accept", "application/json")
                conn.setRequestProperty("Cookie", cookie)
                conn.setRequestProperty("X-Bridge-Session", binding)
                if (conn.responseCode != 200) return AppLog.i("questions: the core answered ${conn.responseCode}")
                conn.inputStream.bufferedReader().use { it.readText() }
            } finally {
                conn.disconnect()
            }
            val open = Questions.open(body)
            val fresh = Questions.fresh(open, prefs.getStringSet(KEY_NOTIFIED, emptySet()).orEmpty())
            // Only what is still open is kept, so the set stays small.
            prefs.edit().putStringSet(KEY_NOTIFIED, open.map { it.id }.toSet()).apply()
            val nm = ctx.getSystemService(NotificationManager::class.java)
            if (open.isEmpty()) return nm.cancel(NOTIFICATION_ID)
            if (fresh.isEmpty() || Updater.foreground) return
            nm.createNotificationChannel(NotificationChannel(CHANNEL, "Questions", NotificationManager.IMPORTANCE_HIGH))
            val ask = fresh.last()
            val tap = PendingIntent.getActivity(ctx, 42,
                Intent(ctx, MainActivity::class.java).putExtra(MainActivity.EXTRA_TAB, "questions").addFlags(Intent.FLAG_ACTIVITY_NEW_TASK),
                PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT)
            fun base() = Notification.Builder(ctx, CHANNEL)
                .setSmallIcon(R.drawable.ic_stat_fridolin)
                .setColor(Midnight.VIOLET)
                .setContentTitle(if (open.size == 1) "Fridolin has a question" else "Fridolin has ${open.size} questions")
                .setContentIntent(tap)
                .setAutoCancel(true)
            // The question's text stays off the lock screen.
            val n = base()
                .setContentText(ask.text.take(200))
                .setSubText(ask.source.takeIf { it.isNotEmpty() })
                .setStyle(Notification.BigTextStyle().bigText(ask.text.take(1000)))
                .setVisibility(Notification.VISIBILITY_PRIVATE)
                .setPublicVersion(base().build())
                .build()
            nm.notify(NOTIFICATION_ID, n)
        }
    }
}
