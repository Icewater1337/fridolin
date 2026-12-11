package local.plaudsync

import android.content.Context
import android.net.Uri
import android.provider.OpenableColumns
import android.webkit.CookieManager
import java.net.HttpURLConnection
import java.net.URL
import java.util.UUID

/**
 * Sends files shared into the app (the Android share sheet) to Fridolin's chat, as the web app's
 * paperclip does: one multipart POST to /api/app/attach with the web app's session. The core
 * saves them like WhatsApp media and hands them to the brain; it limits their size and cleans
 * their names. File contents are never logged here, only how many files went.
 */
object Attach {
    const val MAX_FILES = 10

    /** The header of one multipart part; quotes, backslashes and line breaks in [filename] cannot break out of it. */
    fun fileHeader(boundary: String, filename: String): String {
        val safe = filename.replace(Regex("[\\r\\n]"), " ").replace("\\", "_").replace("\"", "'")
        return "--$boundary\r\nContent-Disposition: form-data; name=\"file\"; filename=\"$safe\"\r\n" +
            "Content-Type: application/octet-stream\r\n\r\n"
    }

    fun textPart(boundary: String, text: String) =
        "--$boundary\r\nContent-Disposition: form-data; name=\"text\"\r\n\r\n$text\r\n"

    fun end(boundary: String) = "--$boundary--\r\n"

    private fun nameOf(ctx: Context, uri: Uri, index: Int): String {
        val shown = runCatching {
            ctx.contentResolver.query(uri, arrayOf(OpenableColumns.DISPLAY_NAME), null, null, null)?.use {
                if (it.moveToFirst()) it.getString(0) else null
            }
        }.getOrNull()
        return shown?.takeIf { it.isNotBlank() } ?: uri.lastPathSegment?.substringAfterLast('/') ?: "shared-$index"
    }

    /**
     * Uploads [uris] with [text] as the caption. Returns null when it went, else a line to tell
     * the person. Blocks: call it off the main thread.
     */
    fun send(ctx: Context, origin: String, uris: List<Uri>, text: String?): String? {
        if (uris.isEmpty() && text.isNullOrBlank()) return "Nothing to send."
        if (uris.size > MAX_FILES) return "Fridolin takes at most $MAX_FILES files at once."
        val binding = QuestionWatch.binding(ctx) ?: return "Open Fridolin once and sign in first."
        val cookie = CookieManager.getInstance().getCookie(origin) ?: return "Open Fridolin once and sign in first."
        val boundary = "fridolin-" + UUID.randomUUID()
        val conn = URL("$origin/api/app/attach").openConnection() as HttpURLConnection
        return try {
            conn.requestMethod = "POST"
            conn.connectTimeout = 15_000
            conn.readTimeout = 120_000
            conn.setChunkedStreamingMode(0) // files stream from their app, never held in memory
            conn.doOutput = true
            conn.setRequestProperty("Content-Type", "multipart/form-data; boundary=$boundary")
            conn.setRequestProperty("Accept", "application/json")
            conn.setRequestProperty("Cookie", cookie)
            conn.setRequestProperty("X-Bridge-Session", binding)
            conn.setRequestProperty("X-Bridge-Dashboard", "1")
            conn.outputStream.use { out ->
                if (!text.isNullOrBlank()) out.write(textPart(boundary, text).toByteArray())
                uris.forEachIndexed { i, uri ->
                    out.write(fileHeader(boundary, nameOf(ctx, uri, i)).toByteArray())
                    ctx.contentResolver.openInputStream(uri)?.use { it.copyTo(out) }
                        ?: throw java.io.IOException("cannot read a shared file")
                    out.write("\r\n".toByteArray())
                }
                out.write(end(boundary).toByteArray())
            }
            AppLog.i("share: sent ${uris.size} file(s), the core answered ${conn.responseCode}")
            when (val code = conn.responseCode) {
                in 200..299 -> null
                401 -> "Signed out: open Fridolin and sign in again."
                413 -> "Too large: Fridolin refused the file."
                else -> "Fridolin refused it ($code)."
            }
        } catch (e: Exception) {
            AppLog.i("share: failed (${e.javaClass.simpleName})")
            "Could not reach Fridolin. Is Tailscale on?"
        } finally {
            conn.disconnect()
        }
    }
}
