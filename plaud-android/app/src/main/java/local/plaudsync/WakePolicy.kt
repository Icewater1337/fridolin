package local.plaudsync

import java.text.SimpleDateFormat
import java.util.Date
import java.util.Locale

/**
 * The decisions of always-listening mode ([ListenService]), pure and tested on the JVM
 * (WakePolicyTest): when the wake-word detector runs ([Gate]), when a recording after the wake
 * word ends ([Endpointer]), and the WAV file it is kept in. Audio is 16 kHz mono 16-bit PCM, in
 * frames of [FRAME_MS].
 */
object WakePolicy {
    const val RATE = 16000
    const val FRAME_MS = 100
    const val FRAME = RATE * FRAME_MS / 1000

    /** Detector thresholds (sherpa-onnx keywords_threshold): lower hears more, and more that was not the wake word. */
    const val THRESHOLD = 0.3f
    const val THRESHOLD_SENSITIVE = 0.2f
    /** How much the keyword's tokens are boosted while decoding (keywords_score). */
    const val SCORE = 1.5f

    /** Root mean square of a frame of 16-bit samples. */
    fun rms(frame: ShortArray, n: Int = frame.size): Double {
        if (n == 0) return 0.0
        var sum = 0.0
        for (i in 0 until n) sum += frame[i].toDouble() * frame[i]
        return Math.sqrt(sum / n)
    }

    /**
     * Follows the background noise (a slow average of quiet frames) and says which frames are
     * louder than it by enough to be speech. Starts as if the room were quiet.
     */
    class Noise(private var floor: Double = 100.0) {
        fun loud(rms: Double): Boolean {
            val loud = rms > floor * 2.5 + 150
            // Only quiet frames move the floor, and only slowly, so speech does not raise it.
            if (!loud) floor += (rms - floor) * 0.05 else floor += (rms - floor) * 0.002
            return loud
        }
    }

    /**
     * Runs the detector only around sound: a frame that is loud opens the gate, together with the
     * [preRollFrames] before it (the start of "Hey"), and it closes after [holdFrames] quiet ones.
     * The detector, the costly part, then sleeps through a quiet room.
     */
    class Gate(val noise: Noise = Noise(), private val preRollFrames: Int = 10, private val holdFrames: Int = 15) {
        private val ring = ArrayDeque<ShortArray>()
        private var quiet = Int.MAX_VALUE

        /** Whether the gate is open after the last frame. */
        val open get() = quiet < holdFrames

        /**
         * Takes a frame; returns the frames to feed to the detector now, oldest first (the
         * pre-roll with the frame that opened the gate), or none while the gate is shut.
         * [closed] is called when the gate shuts, to reset the detector.
         */
        fun frame(frame: ShortArray, closed: () -> Unit = {}): List<ShortArray> {
            val wasOpen = open
            quiet = if (noise.loud(rms(frame))) 0 else if (quiet == Int.MAX_VALUE) quiet else quiet + 1
            return when {
                open && wasOpen -> listOf(frame)
                open -> (ring + listOf(frame)).also { ring.clear() }
                else -> {
                    if (wasOpen) closed()
                    ring.addLast(frame)
                    while (ring.size > preRollFrames) ring.removeFirst()
                    emptyList()
                }
            }
        }
    }

    /**
     * When a recording after the wake word ends: [silenceMs] of quiet once speech was heard, or
     * [noSpeechMs] without any, or at [maxMs]. A recording in which no speech followed the wake
     * word is dropped ([State.EMPTY]): the wake word was most likely misheard.
     */
    class Endpointer(
        private val silenceMs: Int = 1500,
        private val noSpeechMs: Int = 6000,
        private val maxMs: Int = 5 * 60_000,
        private val noise: Noise = Noise(),
    ) {
        enum class State { RECORDING, DONE, EMPTY }

        private var elapsed = 0
        private var quietMs = 0
        private var speechMs = 0

        fun frame(rms: Double): State {
            elapsed += FRAME_MS
            if (noise.loud(rms)) {
                speechMs += FRAME_MS
                quietMs = 0
            } else {
                quietMs += FRAME_MS
            }
            // Speech is at least a few loud frames: a cough or a door is not.
            val spoke = speechMs >= 300
            return when {
                elapsed >= maxMs -> if (spoke) State.DONE else State.EMPTY
                spoke && quietMs >= silenceMs -> State.DONE
                !spoke && elapsed >= noSpeechMs -> State.EMPTY
                else -> State.RECORDING
            }
        }
    }

    /** A recording's name, the time it started, as the phone app names every recording (and Fridolin expects). */
    /**
     * Whether a recording after the wake word is sent: only one the [Endpointer] ended after speech.
     * One still [Endpointer.State.RECORDING] was cut off by Stop or a lost microphone, a half question.
     */
    fun send(state: Endpointer.State) = state == Endpointer.State.DONE

    fun name(at: Long): String = SimpleDateFormat("yyyy-MM-dd_HH-mm-ss", Locale.ROOT).format(Date(at))

    /**
     * The id of the question a recording asks Fridolin, by its name: the same on every retry, so
     * that Fridolin asks it once.
     */
    fun questionId(name: String) = "wake-$name"

    /** How long the answer to a wake-word question is waited for. */
    const val ANSWER_WAIT_MS = 10 * 60_000L

    /** The 44-byte header of a 16 kHz mono 16-bit WAV file with [dataBytes] of samples. */
    fun wavHeader(dataBytes: Int): ByteArray {
        val b = java.nio.ByteBuffer.allocate(44).order(java.nio.ByteOrder.LITTLE_ENDIAN)
        b.put("RIFF".toByteArray()).putInt(36 + dataBytes).put("WAVE".toByteArray())
        b.put("fmt ".toByteArray()).putInt(16).putShort(1).putShort(1).putInt(RATE).putInt(RATE * 2).putShort(2).putShort(16)
        b.put("data".toByteArray()).putInt(dataBytes)
        return b.array()
    }
}
