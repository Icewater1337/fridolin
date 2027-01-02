package local.plaudsync

import android.Manifest
import android.annotation.SuppressLint
import android.app.Activity
import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.app.Service
import android.content.Context
import android.content.Intent
import android.content.pm.PackageManager
import android.content.pm.ServiceInfo
import android.media.AudioDeviceCallback
import android.media.AudioDeviceInfo
import android.media.AudioFormat
import android.media.AudioManager
import android.media.AudioRecord
import android.media.MediaRecorder
import android.media.ToneGenerator
import android.media.audiofx.AcousticEchoCanceler
import android.net.ConnectivityManager
import android.net.Network
import android.os.Handler
import android.os.IBinder
import android.os.Looper
import android.os.VibrationEffect
import android.os.Vibrator
import com.k2fsa.sherpa.onnx.KeywordSpotter
import com.k2fsa.sherpa.onnx.KeywordSpotterConfig
import com.k2fsa.sherpa.onnx.OnlineModelConfig
import com.k2fsa.sherpa.onnx.OnlineTransducerModelConfig
import java.io.File
import java.io.RandomAccessFile
import java.util.concurrent.Callable
import java.util.concurrent.Executors
import java.util.concurrent.Future
import java.util.concurrent.TimeUnit

/** The always-listening settings (docs/PLAUD.md, "Always listening"). */
object ListenPrefs {
    private fun prefs(ctx: Context) = ctx.getSharedPreferences("listen", Context.MODE_PRIVATE)

    fun enabled(ctx: Context) = prefs(ctx).getBoolean("enabled", false)
    fun setEnabled(ctx: Context, on: Boolean) = prefs(ctx).edit().putBoolean("enabled", on).apply()

    /** A lower detector threshold: hears "Hey Frido" more readily, and more that was not. */
    fun sensitive(ctx: Context) = prefs(ctx).getBoolean("sensitive", false)
    fun setSensitive(ctx: Context, on: Boolean) = prefs(ctx).edit().putBoolean("sensitive", on).apply()

    /** Listen through a connected Bluetooth headset's microphone (the default), rather than always the phone's. */
    fun headset(ctx: Context) = prefs(ctx).getBoolean("headset", true)
    fun setHeadset(ctx: Context, on: Boolean) = prefs(ctx).edit().putBoolean("headset", on).apply()

    /** After the wake word, a streamed conversation ([Conversation]) rather than one recorded question. */
    fun conversation(ctx: Context) = prefs(ctx).getBoolean("conversation", true)
    fun setConversation(ctx: Context, on: Boolean) = prefs(ctx).edit().putBoolean("conversation", on).apply()
}

/**
 * Always listening: a microphone foreground service that waits for the wake word "Hey Frido" on
 * the phone, offline (sherpa-onnx's keyword spotter, [WakePolicy]), and only then records what
 * follows, until the speaker pauses, into `wake/` ([WakeOutbox]), from where it goes to Fridolin
 * at once. Fridolin transcribes it and asks its voice brain, as a question typed in the owner's
 * chat; the app fetches the answer and reads it aloud ([Speaker]), with the microphone closed
 * meanwhile. Before the wake word, no audio is kept or sent anywhere.
 *
 * It listens through a Bluetooth headset when one is connected (LE Audio, else classic SCO), else
 * the phone's microphone, and starts over with the other when a headset comes or goes, or after a
 * phone call.
 *
 * With [ListenPrefs.conversation] the wake word opens a conversation instead ([Conversation],
 * [converse]): each turn streams to ElevenLabs' realtime Scribe while it is said ([RealtimeStt]),
 * its transcript goes to Fridolin as a question, and the answer is read sentence by sentence as it
 * comes; then it listens on for a follow-up. Through the phone's microphone, with the echo
 * canceller, the microphone stays open while the answer is read, and talking over it stops it
 * ([BargeIn]); through a headset it closes meanwhile, as for any answer. Without a token (no
 * ElevenLabs key on Fridolin, an older Fridolin) the first turn goes as a recorded clip.
 */
class ListenService : Service() {
    companion object {
        const val ACTION_STOP = "local.plaudsync.LISTEN_STOP"
        /** Ends the conversation, and listens for the wake word again. */
        const val ACTION_END = "local.plaudsync.LISTEN_END"
        const val REQ_PERMISSIONS = 6
        private const val NOTIFICATION = 2
        private const val SPEAK_MAX_MS = 3 * 60_000L

        @Volatile var status = "Off"
            private set

        /** Turns always listening on or off from a screen, asking for the microphone first. */
        fun setEnabled(a: Activity, on: Boolean) {
            ListenPrefs.setEnabled(a, on)
            AppLog.i(if (on) "always listening on" else "always listening off")
            if (!on) {
                a.stopService(Intent(a, ListenService::class.java))
                return
            }
            val missing = arrayOf(Manifest.permission.RECORD_AUDIO, Manifest.permission.POST_NOTIFICATIONS)
                .filter { a.checkSelfPermission(it) != PackageManager.PERMISSION_GRANTED }
            if (missing.isEmpty()) startIfOn(a) else a.requestPermissions(missing.toTypedArray(), REQ_PERMISSIONS)
        }

        /** A setting changed: starts over with it. */
        fun restart(ctx: Context) {
            if (!ListenPrefs.enabled(ctx)) return
            ctx.stopService(Intent(ctx, ListenService::class.java))
            startIfOn(ctx)
        }

        /**
         * Starts listening when it is on and the microphone is allowed. Only from a screen the
         * owner sees: Android does not let a microphone service start from the background, so
         * after a reboot, or once Android stopped the app, it resumes when the app is opened.
         */
        fun startIfOn(ctx: Context) {
            if (!ListenPrefs.enabled(ctx) || !Fridolin.enabled) return
            if (ctx.checkSelfPermission(Manifest.permission.RECORD_AUDIO) != PackageManager.PERMISSION_GRANTED) return
            runCatching { ctx.startForegroundService(Intent(ctx, ListenService::class.java)) }
                .onFailure { AppLog.i("always listening could not start: ${it.message}") }
        }
    }

    @Volatile private var running = true
    /** Set when the microphone to use may have changed: the loop opens it again. */
    @Volatile private var reopen = false
    /** Whether the input is a headset (in communication mode), where the cue must play too. */
    @Volatile private var headsetInUse = false
    /** An answer is being read: the microphone stays closed, and out of call mode, until it is done. */
    @Volatile private var speaking = false
    /** The microphone stays closed until the answer on its way is read too, not only the part being read. */
    @Volatile private var hushed = false

    // --- the conversation (Conversation.kt) ---
    /** The conversation after a wake word while it is open; null outside one. */
    @Volatile private var talk: Conversation? = null
    /** The token for the conversation's next turn, fetched ahead (each is good for one session). */
    @Volatile private var nextToken: Future<Fridolin.SpeechToken>? = null
    /** An answer is on its way: its parts are being fetched and queued. */
    @Volatile private var answering = false
    /** Bumped to drop the rest of an answer that was talked over, or whose conversation ended. */
    @Volatile private var answerSeq = 0
    /** Set while the echo canceller runs on the microphone: an answer is then read with it open. */
    @Volatile private var echoCancelled = false
    /** Listens for the owner talking over the answer being read; null while none is. */
    @Volatile private var bargeIn: BargeIn? = null
    /** The conversation's noise floor, kept when the microphone is opened again. */
    private var talkNoise = WakePolicy.Noise()
    private val net = Executors.newCachedThreadPool()
    private lateinit var speaker: Speaker
    private lateinit var audio: AudioManager
    private lateinit var worker: Thread
    private val uploads = Executors.newSingleThreadExecutor()
    private val answers = Executors.newSingleThreadExecutor()
    private val main = Handler(Looper.getMainLooper())

    private val devices = object : AudioDeviceCallback() {
        override fun onAudioDevicesAdded(added: Array<out AudioDeviceInfo>) { if (added.any(::isHeadset)) reopen = true }
        override fun onAudioDevicesRemoved(removed: Array<out AudioDeviceInfo>) { if (removed.any(::isHeadset)) reopen = true }
    }
    private val modes = AudioManager.OnModeChangedListener { reopen = true }
    private val network = object : ConnectivityManager.NetworkCallback() {
        override fun onAvailable(n: Network) = sendWaiting()
    }
    // What failed to go is tried again with the network back, and every few minutes besides.
    private val retry = object : Runnable {
        override fun run() {
            sendWaiting()
            main.postDelayed(this, 5 * 60_000L)
        }
    }

    override fun onBind(intent: Intent?): IBinder? = null

    override fun onCreate() {
        super.onCreate()
        AppLog.init(this)
        audio = getSystemService(AudioManager::class.java)
        getSystemService(NotificationManager::class.java).createNotificationChannel(
            NotificationChannel("listen", "Always listening", NotificationManager.IMPORTANCE_LOW).apply { setShowBadge(false) }
        )
        try {
            startForeground(NOTIFICATION, notification("Starting"), ServiceInfo.FOREGROUND_SERVICE_TYPE_MICROPHONE)
        } catch (e: Exception) {
            // Started where Android does not allow the microphone (from the background): wait for the app to be opened.
            AppLog.i("always listening could not start: ${e.message}")
            running = false
            stopSelf()
            return
        }
        audio.registerAudioDeviceCallback(devices, main)
        audio.addOnModeChangedListener(mainExecutor, modes)
        getSystemService(ConnectivityManager::class.java).registerDefaultNetworkCallback(network)
        main.post(retry)
        speaker = Speaker(this, speakLocked = { true }) { if (!speaker.busy) speaking = false }
        worker = Thread(::listen, "listen").apply { start() }
    }

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        if (intent?.action == ACTION_END) {
            endTalk("End in the notification")
            main.post { speaker.stop() }
        }
        if (intent?.action == ACTION_STOP) {
            ListenPrefs.setEnabled(this, false)
            AppLog.i("always listening off (notification)")
            stopSelf()
        }
        // Not sticky: Android would restart it in the background, where the microphone is not allowed.
        return START_NOT_STICKY
    }

    override fun onDestroy() {
        running = false
        main.removeCallbacksAndMessages(null)
        if (::worker.isInitialized) {
            audio.unregisterAudioDeviceCallback(devices)
            audio.removeOnModeChangedListener(modes)
            runCatching { getSystemService(ConnectivityManager::class.java).unregisterNetworkCallback(network) }
            worker.join(2000)
        }
        uploads.shutdown()
        answers.shutdownNow()
        net.shutdownNow()
        if (::speaker.isInitialized) speaker.shutdown()
        setStatus("Off")
        super.onDestroy()
    }

    private fun isHeadset(d: AudioDeviceInfo) = d.type == AudioDeviceInfo.TYPE_BLE_HEADSET || d.type == AudioDeviceInfo.TYPE_BLUETOOTH_SCO

    // --- listening ------------------------------------------------------------------------------

    private fun listen() {
        val spotter = try {
            spotter()
        } catch (e: Throwable) {
            AppLog.i("always listening: the wake-word model did not load: ${e.message}")
            setStatus("The wake-word detector did not start")
            return
        }
        try {
            while (running) {
                reopen = false
                if (speaking || hushed && answering) {
                    leaveCommunication() // the answer is read as media, on the headset's or the phone's speaker
                    setStatus("Reading the answer")
                    Thread.sleep(200)
                    continue
                }
                hushed = false
                if (inCall()) {
                    setStatus("Paused during a call")
                    Thread.sleep(2000)
                    continue
                }
                val input = useInput()
                headsetInUse = input != null
                val rec = openRecord(input)
                if (rec == null) {
                    setStatus("The microphone is not available")
                    Thread.sleep(5000)
                    continue
                }
                setStatus(if (talk != null) "In a conversation · ${label(input)}" else "Listening for “Hey Frido” · ${label(input)}")
                AppLog.i("always listening: listening with ${label(input)}")
                try {
                    rec.startRecording()
                    // A conversation goes on where it was once the microphone is back (after an answer read through a headset).
                    if (talk != null) converse(rec) else detect(spotter, rec)
                } finally {
                    rec.stop()
                    rec.release()
                }
            }
        } catch (_: InterruptedException) {
        } finally {
            leaveCommunication()
            spotter.release()
        }
    }

    /** Feeds what the gate lets through to the detector until the microphone changes; records after each wake word. */
    private fun detect(spotter: KeywordSpotter, rec: AudioRecord) {
        var gate = WakePolicy.Gate()
        var stream = spotter.createStream("")
        val buf = ShortArray(WakePolicy.FRAME)
        while (running && !reopen) {
            if (!readFrame(rec, buf)) return
            var heard = false
            for (f in gate.frame(buf.copyOf()) { spotter.reset(stream) }) {
                stream.acceptWaveform(FloatArray(f.size) { f[it] / 32768f }, WakePolicy.RATE)
                while (spotter.isReady(stream)) spotter.decode(stream)
                if (spotter.getResult(stream).keyword.isNotEmpty()) heard = true
            }
            if (!heard) continue
            AppLog.i("always listening: heard the wake word")
            if (ListenPrefs.conversation(this)) {
                startTalk(gate.noise)
                converse(rec)
            } else record(rec, gate.noise)
            stream.release()
            stream = spotter.createStream("")
            gate = WakePolicy.Gate(gate.noise)
        }
        stream.release()
    }

    /** Records after the wake word, between a cue and a closing cue, until [WakePolicy.Endpointer] says it ended. */
    private fun record(rec: AudioRecord, noise: WakePolicy.Noise) {
        setStatus("Recording")
        cue(start = true)
        val buf = ShortArray(WakePolicy.FRAME)
        repeat(2) { readFrame(rec, buf) } // the cue itself
        val name = WakePolicy.name(System.currentTimeMillis())
        val part = File(WakeOutbox.dir(this), "$name.wav.part")
        val end = WakePolicy.Endpointer(noise = noise)
        var bytes = 0
        var state = WakePolicy.Endpointer.State.RECORDING
        RandomAccessFile(part, "rw").use { out ->
            out.setLength(0)
            out.write(WakePolicy.wavHeader(0))
            val frame = java.nio.ByteBuffer.allocate(buf.size * 2).order(java.nio.ByteOrder.LITTLE_ENDIAN)
            while (running && state == WakePolicy.Endpointer.State.RECORDING) {
                if (!readFrame(rec, buf)) break
                frame.clear()
                frame.asShortBuffer().put(buf)
                out.write(frame.array())
                bytes += frame.capacity()
                state = end.frame(WakePolicy.rms(buf))
            }
            out.seek(0)
            out.write(WakePolicy.wavHeader(bytes))
        }
        cue(start = false)
        if (!WakePolicy.send(state)) {
            part.delete()
            AppLog.i(
                if (state == WakePolicy.Endpointer.State.EMPTY) "always listening: nothing was said after the wake word, dropped"
                else "always listening: the question was cut off (stopped, or the microphone was taken), dropped",
            )
            return
        }
        check(part.renameTo(File(part.parentFile, "$name.wav"))) { "could not keep $name.wav" }
        AppLog.i("always listening: recorded $name.wav (${bytes / (WakePolicy.RATE * 2)} s)")
        sendWaiting()
    }

    private fun readFrame(rec: AudioRecord, buf: ShortArray): Boolean {
        var got = 0
        while (got < buf.size) {
            val n = rec.read(buf, got, buf.size - got)
            if (n <= 0) {
                AppLog.i("always listening: the microphone stopped ($n)")
                return false
            }
            got += n
        }
        return true
    }

    private fun spotter(): KeywordSpotter {
        val config = KeywordSpotterConfig().apply {
            featConfig.sampleRate = WakePolicy.RATE
            featConfig.featureDim = 80
            modelConfig = OnlineModelConfig().apply {
                transducer = OnlineTransducerModelConfig().apply {
                    encoder = "kws/encoder.onnx"
                    decoder = "kws/decoder.onnx"
                    joiner = "kws/joiner.onnx"
                }
                tokens = "kws/tokens.txt"
                modelType = "zipformer2"
                numThreads = 1
            }
            keywordsFile = "kws/keywords.txt"
            keywordsThreshold = if (ListenPrefs.sensitive(this@ListenService)) WakePolicy.THRESHOLD_SENSITIVE else WakePolicy.THRESHOLD
            keywordsScore = WakePolicy.SCORE
        }
        return KeywordSpotter(assets, config)
    }

    // --- a conversation -------------------------------------------------------------------------

    /** What one turn of a conversation came to. */
    private sealed class Heard {
        /** Nothing was said: the conversation ends. */
        object Silence : Heard()
        class Said(val text: String, val seconds: Double) : Heard()
        /** It could not be transcribed; [frames] is the turn's audio. */
        class Failed(val why: String, val frames: List<ShortArray>) : Heard()
    }

    /** Opens a conversation after the wake word, fetching the first turn's token meanwhile. */
    private fun startTalk(noise: WakePolicy.Noise) {
        talkNoise = noise
        nextToken = fetchToken()
        talk = Conversation()
        AppLog.i("conversation: started")
        cue(start = true)
    }

    private fun fetchToken(): Future<Fridolin.SpeechToken>? =
        runCatching { net.submit(Callable { Fridolin.speechToken(this) }) }.getOrNull()

    /** Ends the open conversation, and drops what of its answer is still to come. */
    private fun endTalk(why: String) {
        if (talk == null) return
        talk = null
        answerSeq++
        answering = false
        nextToken?.cancel(true)
        nextToken = null
        AppLog.i("conversation: ended ($why)")
        setStatus("Listening for “Hey Frido”")
    }

    /**
     * The turns of the open conversation on [rec], until it ends or the microphone must be opened
     * again. While an answer comes and is read it only reads the microphone, for [BargeIn].
     */
    private fun converse(rec: AudioRecord) {
        // The echo canceller, where there is one: without it, the phone would hear its own answer.
        val aec = if (!headsetInUse && AcousticEchoCanceler.isAvailable()) runCatching {
            AcousticEchoCanceler.create(rec.audioSessionId)?.apply { setEnabled(true) }
        }.getOrNull() else null
        echoCancelled = aec?.getEnabled() == true
        val buf = ShortArray(WakePolicy.FRAME)
        // The last frames before a barge-in: the start of what was said over the answer.
        val recent = ArrayDeque<ShortArray>()
        var barged = false
        try {
            while (running && !reopen) {
                val talk = talk ?: return
                if (answering || speaking) {
                    if (!readFrame(rec, buf)) return
                    recent.addLast(buf.copyOf())
                    if (recent.size > 6) recent.removeFirst()
                    if (speaking && bargeIn?.frame(WakePolicy.rms(buf)) == true) {
                        interrupt()
                        barged = true
                    }
                    continue
                }
                bargeIn = null
                if (talk.over()) return endTalk("it reached its length")
                setStatus(if (talk.turn == 0) "Listening" else "Listening for a follow-up")
                // Only after a barge-in: else the frames are the answer's last words.
                val heard = hear(rec, talk.turn, if (barged) recent.toList() else emptyList())
                recent.clear()
                barged = false
                when (heard) {
                    null -> return
                    is Heard.Silence -> return endTalk(if (talk.turn == 0) "nothing was said" else "no follow-up")
                    is Heard.Failed -> {
                        AppLog.i("conversation: turn ${talk.turn} could not be streamed: ${heard.why}")
                        endTalk("streaming failed")
                        // The first turn goes the way it did before conversations: a clip Fridolin transcribes.
                        if (talk.turn == 0) saveClip(heard.frames) else say("Sorry, I did not catch that.")
                        return
                    }
                    is Heard.Said -> {
                        if (Conversation.isStop(heard.text)) return endTalk("the owner said stop")
                        nextToken = fetchToken()
                        ask(heard, talk.turn)
                        talk.next()
                    }
                }
            }
        } finally {
            echoCancelled = false
            aec?.release()
        }
    }

    /**
     * One turn: streams what is said to ElevenLabs once its token is there (the audio before it
     * waits in memory), until a pause ends it; null when it was cut off (stopped, the microphone
     * gone, the conversation ended).
     */
    private fun hear(rec: AudioRecord, turn: Int, preRoll: List<ShortArray>): Heard? {
        val end = WakePolicy.Endpointer(
            silenceMs = Conversation.SILENCE_MS,
            noSpeechMs = if (turn == 0) 6_000 else Conversation.FOLLOW_UP_MS,
            noise = talkNoise,
        )
        val tokenF = nextToken
        val frames = ArrayList<ShortArray>()
        var stt: RealtimeStt? = null
        var failed: String? = if (tokenF == null) "no speech token" else null
        fun connect(t: Fridolin.SpeechToken) {
            stt = RealtimeStt(t.token, t.model).also { s -> frames.forEach(s::send) }
        }
        var state = WakePolicy.Endpointer.State.RECORDING
        for (f in preRoll) {
            frames += f
            state = end.frame(WakePolicy.rms(f))
        }
        val buf = ShortArray(WakePolicy.FRAME)
        if (turn == 0) repeat(2) { readFrame(rec, buf) } // the cue itself
        while (running && !reopen && talk != null && state == WakePolicy.Endpointer.State.RECORDING) {
            if (!readFrame(rec, buf)) break
            val f = buf.copyOf()
            frames += f
            val s = stt
            if (s != null) s.send(f)
            else if (failed == null && tokenF!!.isDone) {
                try { connect(tokenF.get()) } catch (e: Exception) { failed = "no speech token: ${(e.cause ?: e).message}" }
            }
            state = end.frame(WakePolicy.rms(buf))
        }
        if (state != WakePolicy.Endpointer.State.DONE) {
            stt?.close()
            return if (state == WakePolicy.Endpointer.State.EMPTY) Heard.Silence else null
        }
        cue(start = false)
        setStatus("Thinking")
        if (stt == null && failed == null) {
            try { connect(tokenF!!.get(10, TimeUnit.SECONDS)) } catch (e: Exception) { failed = "no speech token: ${(e.cause ?: e).message}" }
        }
        val s = stt ?: return Heard.Failed(failed ?: "no speech token", frames)
        val text = s.finish() ?: return Heard.Failed(s.session.error ?: "no transcript in time", frames)
        return if (text.isBlank()) Heard.Silence else Heard.Said(text.trim(), s.seconds)
    }

    /** Sends a turn as Fridolin's question and reads its answer as it comes, part by part. */
    private fun ask(heard: Heard.Said, turn: Int) {
        val seq = ++answerSeq
        answering = true
        val sent = runCatching {
            net.execute {
                try {
                    answer(seq, heard, turn)
                } catch (e: Exception) {
                    AppLog.i("conversation: the question did not reach Fridolin: ${e.message}")
                    say("Sorry, that did not reach Fridolin.", seq)
                } finally {
                    // After the parts' own posts: the loop sees the answer over only once the last is queued.
                    main.post { if (seq == answerSeq) answering = false }
                }
            }
        }
        if (sent.isFailure) answering = false
    }

    private fun answer(seq: Int, heard: Heard.Said, turn: Int) {
        val rid = Fridolin.newQuestionId()
        Fridolin.ask(this, rid, heard.text.toByteArray(), talk = Fridolin.Talk(turn, heard.seconds))
        AppLog.i("conversation: turn $turn sent (${"%.1f".format(heard.seconds)} s streamed)")
        var have = 0
        val until = System.currentTimeMillis() + WakePolicy.ANSWER_WAIT_MS
        while (running && seq == answerSeq && System.currentTimeMillis() < until) {
            val r = try {
                Fridolin.reply(this, rid, have)
            } catch (e: Exception) {
                AppLog.i("conversation: fetching the answer failed, will retry: ${e.message}")
                Thread.sleep(2_000)
                continue
            }
            for (p in r.parts) say(p, seq)
            have += r.parts.size
            when (r.state) {
                "waiting" -> continue
                "done" -> r.text?.let { say(it, seq) }
                "failed" -> {
                    AppLog.i("conversation: Fridolin could not answer: ${r.error}")
                    say("Sorry, Fridolin could not answer that.", seq)
                }
                else -> AppLog.i("conversation: Fridolin no longer knows the question (restarted?); its answer is in WhatsApp")
            }
            return
        }
    }

    /** The owner talks over the answer: it stops, and the next turn listens at once. */
    private fun interrupt() {
        AppLog.i("conversation: talked over the answer, listening")
        answerSeq++
        answering = false
        speaking = false
        main.post { speaker.stop(); speaking = false }
    }

    /** Keeps a first turn that could not be streamed as a wake-word clip, for Fridolin to transcribe. */
    private fun saveClip(frames: List<ShortArray>) {
        val name = WakePolicy.name(System.currentTimeMillis())
        val part = File(WakeOutbox.dir(this), "$name.wav.part")
        val bytes = frames.sumOf { it.size } * 2
        RandomAccessFile(part, "rw").use { out ->
            out.setLength(0)
            out.write(WakePolicy.wavHeader(bytes))
            val frame = java.nio.ByteBuffer.allocate(WakePolicy.FRAME * 2).order(java.nio.ByteOrder.LITTLE_ENDIAN)
            for (f in frames) {
                frame.clear()
                frame.asShortBuffer().put(f)
                out.write(frame.array(), 0, f.size * 2)
            }
        }
        check(part.renameTo(File(part.parentFile, "$name.wav"))) { "could not keep $name.wav" }
        AppLog.i("conversation: sending the question as a clip instead ($name.wav)")
        sendWaiting()
    }

    // --- the microphone -------------------------------------------------------------------------

    private fun inCall() = audio.mode == AudioManager.MODE_IN_CALL || audio.mode == AudioManager.MODE_RINGTONE ||
        audio.mode == AudioManager.MODE_CALL_SCREENING

    /**
     * Routes the input to a Bluetooth headset when there is one and that is allowed: LE Audio
     * first, then classic SCO (hands-free). That puts the phone in communication mode, as a call
     * does; without a headset it goes back to normal and the phone's microphone.
     */
    private fun useInput(): AudioDeviceInfo? {
        val all = if (ListenPrefs.headset(this)) audio.availableCommunicationDevices else emptyList()
        val pick = all.firstOrNull { it.type == AudioDeviceInfo.TYPE_BLE_HEADSET } ?: all.firstOrNull { it.type == AudioDeviceInfo.TYPE_BLUETOOTH_SCO }
        if (pick != null) {
            audio.mode = AudioManager.MODE_IN_COMMUNICATION
            if (!audio.setCommunicationDevice(pick)) {
                AppLog.i("always listening: the headset did not take the microphone, using the phone's")
                audio.mode = AudioManager.MODE_NORMAL
                return null
            }
            return pick
        }
        leaveCommunication()
        return null
    }

    private fun leaveCommunication() {
        runCatching { audio.clearCommunicationDevice() }
        if (audio.mode == AudioManager.MODE_IN_COMMUNICATION) audio.mode = AudioManager.MODE_NORMAL
    }

    @SuppressLint("MissingPermission") // startIfOn checks RECORD_AUDIO
    private fun openRecord(input: AudioDeviceInfo?): AudioRecord? {
        // A headset's microphone is reached through the voice-call path; the phone's through the recognizer's, without call processing.
        val source = if (input != null) MediaRecorder.AudioSource.VOICE_COMMUNICATION else MediaRecorder.AudioSource.VOICE_RECOGNITION
        val min = AudioRecord.getMinBufferSize(WakePolicy.RATE, AudioFormat.CHANNEL_IN_MONO, AudioFormat.ENCODING_PCM_16BIT)
        return try {
            AudioRecord(source, WakePolicy.RATE, AudioFormat.CHANNEL_IN_MONO, AudioFormat.ENCODING_PCM_16BIT, maxOf(min, WakePolicy.FRAME * 2 * 4))
                .takeIf { it.state == AudioRecord.STATE_INITIALIZED }
        } catch (e: Exception) {
            AppLog.i("always listening: no microphone: ${e.message}")
            null
        }
    }

    private fun label(input: AudioDeviceInfo?) = when (input?.type) {
        AudioDeviceInfo.TYPE_BLE_HEADSET -> "${input.productName} (LE Audio)"
        AudioDeviceInfo.TYPE_BLUETOOTH_SCO -> "${input.productName} (Bluetooth)"
        else -> "phone microphone"
    }

    /** A short tone where the owner hears it (the headset in communication mode, else the speaker) and a tick of vibration. */
    private fun cue(start: Boolean) {
        runCatching {
            val tone = ToneGenerator(if (headsetInUse) AudioManager.STREAM_VOICE_CALL else AudioManager.STREAM_NOTIFICATION, 80)
            tone.startTone(if (start) ToneGenerator.TONE_PROP_BEEP else ToneGenerator.TONE_PROP_ACK, 150)
            main.postDelayed({ tone.release() }, 400)
        }
        runCatching {
            getSystemService(Vibrator::class.java).vibrate(VibrationEffect.createPredefined(if (start) VibrationEffect.EFFECT_TICK else VibrationEffect.EFFECT_DOUBLE_CLICK))
        }
    }

    // --- sending, status ------------------------------------------------------------------------

    private fun sendWaiting() {
        if (!uploads.isShutdown) runCatching { uploads.execute { WakeOutbox.send(this) { rid -> awaitAnswer(rid) } } }
    }

    /** Fetches the answer to a question that was sent and reads it; the site holds each fetch up to 15 s. */
    private fun awaitAnswer(rid: String) {
        if (answers.isShutdown) return
        runCatching {
            answers.execute {
                val until = System.currentTimeMillis() + WakePolicy.ANSWER_WAIT_MS
                while (running && System.currentTimeMillis() < until) {
                    val r = try {
                        Fridolin.reply(this, rid)
                    } catch (e: Exception) {
                        AppLog.i("always listening: fetching the answer failed, will retry: ${e.message}")
                        Thread.sleep(5_000)
                        continue
                    }
                    when (r.state) {
                        "waiting" -> continue
                        "done" -> if (r.text != null) {
                            AppLog.i("always listening: answer received")
                            say(r.text)
                        } else AppLog.i("always listening: Fridolin answered in WhatsApp only")
                        "failed" -> {
                            AppLog.i("always listening: Fridolin could not answer: ${r.error}")
                            say("Sorry, Fridolin could not answer that.")
                        }
                        else -> AppLog.i("always listening: Fridolin no longer knows the question (restarted?); its answer is in WhatsApp")
                    }
                    return@execute
                }
                if (running) AppLog.i("always listening: no answer within ${WakePolicy.ANSWER_WAIT_MS / 60_000} minutes")
            }
        }
    }

    /**
     * Closes the microphone and reads [text]; listening resumes once it is said, or after [SPEAK_MAX_MS]. A part
     * of a conversation's answer ([seq]) is dropped once that answer was talked over or ended, and is read with
     * the microphone open where the echo canceller runs ([BargeIn]).
     */
    private fun say(text: String, seq: Int? = null) {
        main.post {
            if (seq != null && seq != answerSeq) return@post
            // On the main thread, where the speaker's callbacks come, so that none clears it before the answer is queued.
            speaking = true
            speaker.say(text)
            // Nothing to read aloud (only an emoji or code): no callback will clear it, so listen on at once.
            if (!speaker.busy) {
                speaking = false
                return@post
            }
            if (seq != null && talk != null && echoCancelled) {
                if (bargeIn == null) bargeIn = BargeIn()
            } else {
                // The detector must not hear the answer, and a headset in call mode would not play it.
                hushed = true
                reopen = true
            }
            main.removeCallbacks(speakTimeout)
            main.postDelayed(speakTimeout, SPEAK_MAX_MS)
        }
    }

    // An answer held up for good (another app took the audio) must not keep the microphone closed.
    private val speakTimeout = Runnable {
        if (speaking) {
            AppLog.i("always listening: the answer was not read in time, listening again")
            speaker.stop()
            speaking = false
        }
    }

    private fun setStatus(s: String) {
        status = s
        if (running) getSystemService(NotificationManager::class.java).notify(NOTIFICATION, notification(s))
        AppLog.onChange?.invoke()
    }

    private fun notification(text: String): Notification {
        val waiting = WakeOutbox.waiting(this)
        return Notification.Builder(this, "listen")
            .setSmallIcon(R.drawable.ic_stat_fridolin)
            .setColor(Midnight.VIOLET)
            .setContentTitle("Always listening")
            .setContentText(text)
            .apply { if (waiting > 0) setSubText("$waiting waiting to be sent") }
            .setOngoing(true)
            .setOnlyAlertOnce(true)
            .setVisibility(Notification.VISIBILITY_PRIVATE)
            .setContentIntent(PendingIntent.getActivity(this, 30, Intent(this, MainActivity::class.java).putExtra(MainActivity.EXTRA_TAB, "notepin"),
                PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT))
            .apply {
                if (talk != null) addAction(Notification.Action.Builder(null, "End conversation",
                    PendingIntent.getService(this@ListenService, 32, Intent(this@ListenService, ListenService::class.java).setAction(ACTION_END), PendingIntent.FLAG_IMMUTABLE)).build())
            }
            .addAction(Notification.Action.Builder(null, "Stop",
                PendingIntent.getService(this, 31, Intent(this, ListenService::class.java).setAction(ACTION_STOP), PendingIntent.FLAG_IMMUTABLE)).build())
            .build()
    }
}

/**
 * The wake-word recordings waiting in `wake/` to go to Fridolin, oldest first; what does not get
 * through stays for the next try (network back, every few minutes, the app opened). One Fridolin
 * refuses for good ([VoiceQueue.refused]) is kept as `.refused` and not tried again.
 */
object WakeOutbox {
    private val lock = Any()

    fun dir(ctx: Context) = File(ctx.filesDir, "wake").apply { mkdirs() }

    fun waiting(ctx: Context) = dir(ctx).list { _, n -> n.endsWith(".wav") }?.size ?: 0

    /** Sends what waits, each as a question; [sent] hears each one's id. Blocks, so call it off the main thread. */
    fun send(ctx: Context, sent: (String) -> Unit = {}): Unit = synchronized(lock) {
        if (!Fridolin.enabled) return
        for (wav in dir(ctx).listFiles { f -> f.name.endsWith(".wav") }.orEmpty().sortedBy { it.name }) {
            try {
                val rid = WakePolicy.questionId(wav.nameWithoutExtension)
                Fridolin.uploadAudio(ctx, wav.nameWithoutExtension, wav, ext = "wav", src = "wake", rid = rid)
                AppLog.i("sent ${wav.name} to Fridolin (${wav.length() / 1024} KB)")
                wav.delete()
                sent(rid)
            } catch (e: Fridolin.Refused) {
                if (!VoiceQueue.refused(e.code)) {
                    AppLog.i("sending ${wav.name} to Fridolin failed, will retry: ${e.message}")
                    return
                }
                AppLog.i("Fridolin refused ${wav.name}, not sent again: ${e.message}")
                wav.renameTo(File(wav.parentFile, wav.name + ".refused"))
            } catch (e: Exception) {
                AppLog.i("sending ${wav.name} to Fridolin failed, will retry: ${e.message}")
                return
            }
        }
    }
}
