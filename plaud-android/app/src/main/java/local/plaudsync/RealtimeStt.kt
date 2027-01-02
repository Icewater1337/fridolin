package local.plaudsync

import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.Response
import okhttp3.WebSocket
import okhttp3.WebSocketListener
import org.json.JSONObject
import java.net.URLEncoder
import java.nio.ByteBuffer
import java.nio.ByteOrder
import java.util.Base64
import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit

/**
 * One turn of a conversation streamed to ElevenLabs' realtime Scribe while it is said, over a
 * websocket this phone opens itself with a single-use token Fridolin minted (the key stays in
 * Fridolin; docs/PLAUD.md, "Conversation mode"). The end of the turn is the phone's to find
 * ([WakePolicy.Endpointer]): it then commits, and the committed transcript is the turn. Audio is
 * 16 kHz mono PCM, as the microphone gives it. Blocks in [finish]: call it off the main thread.
 */
class RealtimeStt(token: String, model: String, client: OkHttpClient = http) {
    companion object {
        private const val URL = "wss://api.elevenlabs.io/v1/speech-to-text/realtime"
        private val http = OkHttpClient.Builder().pingInterval(15, TimeUnit.SECONDS).build()

        fun url(token: String, model: String): String {
            fun q(s: String) = URLEncoder.encode(s, "UTF-8")
            return "$URL?model_id=${q(model)}&token=${q(token)}&audio_format=pcm_${WakePolicy.RATE}&commit_strategy=manual"
        }

        /** The input_audio_chunk message of [pcm]; with [commit], the turn ends with it. */
        fun chunk(pcm: ShortArray, commit: Boolean = false): String {
            val bytes = ByteBuffer.allocate(pcm.size * 2).order(ByteOrder.LITTLE_ENDIAN).apply { asShortBuffer().put(pcm) }.array()
            // Base64 needs no JSON escaping.
            return "{\"message_type\":\"input_audio_chunk\",\"audio_base_64\":\"${Base64.getEncoder().encodeToString(bytes)}\"," +
                "\"commit\":$commit,\"sample_rate\":${WakePolicy.RATE}}"
        }
    }

    /** What the server said so far, apart from the socket, so that it can be tested. */
    class Session {
        private val done = CountDownLatch(1)
        private val committed = StringBuilder()
        @Volatile private var committing = false

        /** The last partial transcript, for the notification. */
        @Volatile var partial = ""
            private set
        /** Why the session failed, or null. */
        @Volatile var error: String? = null
            private set

        /** Takes one server message: its message_type and text, or an error. */
        fun on(type: String, text: String?, err: String?) {
            when {
                type == "partial_transcript" -> partial = text.orEmpty()
                type == "committed_transcript" -> synchronized(committed) {
                    if (!text.isNullOrBlank()) committed.append(if (committed.isEmpty()) "" else " ").append(text.trim())
                    if (committing) done.countDown()
                }
                type.endsWith("error") || err != null -> fail(err ?: type)
            }
        }

        fun commitSent() {
            committing = true
        }

        /** The session failed, unless its transcript came first (the server closes after it). */
        @Synchronized
        fun fail(why: String) {
            if (done.count == 0L) return
            error = why
            done.countDown()
        }

        /** The turn's transcript once committed ("" when nothing was said), or null on failure or after [ms]. */
        fun await(ms: Long): String? {
            if (!done.await(ms, TimeUnit.MILLISECONDS) || error != null) return null
            return synchronized(committed) { committed.toString() }
        }
    }

    val session = Session()
    private var frames = 0

    private val socket: WebSocket = client.newWebSocket(Request.Builder().url(url(token, model)).build(), object : WebSocketListener() {
        override fun onMessage(webSocket: WebSocket, text: String) {
            val m = runCatching { JSONObject(text) }.getOrNull() ?: return
            session.on(m.optString("message_type"), m.optString("text", ""), m.optString("error").takeIf { it.isNotEmpty() })
        }

        override fun onFailure(webSocket: WebSocket, t: Throwable, response: Response?) {
            session.fail("the connection failed: " + (response?.let { "HTTP ${it.code}" } ?: t.message ?: t.javaClass.simpleName))
        }

        override fun onClosed(webSocket: WebSocket, code: Int, reason: String) {
            session.fail("closed ($code $reason)")
        }
    })

    /** Seconds of audio streamed, which Fridolin counts against the brain's ElevenLabs budget. */
    val seconds get() = frames * WakePolicy.FRAME_MS / 1000.0

    /** Streams one frame; OkHttp queues it until the socket is open. */
    fun send(pcm: ShortArray) {
        frames++
        if (!socket.send(chunk(pcm))) session.fail("the connection is closed")
    }

    /** Ends the turn: commits and waits up to [ms] for its transcript; null when it failed. */
    fun finish(ms: Long = 6_000): String? {
        session.commitSent()
        if (!socket.send(chunk(ShortArray(0), commit = true))) session.fail("the connection is closed")
        return session.await(ms).also { close() }
    }

    fun close() {
        socket.close(1000, null)
    }
}
