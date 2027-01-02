package local.plaudsync

import java.util.Locale

/**
 * A conversation after "Hey Frido" (docs/PLAUD.md, "Conversation mode"): turn after turn, each
 * streamed to ElevenLabs' realtime Scribe while it is said ([RealtimeStt]) and answered aloud
 * sentence by sentence, until nobody speaks for [FOLLOW_UP_MS] after an answer, the owner says a
 * stop phrase ([isStop]), taps End in the notification, or it reaches [MAX_TURNS] or [MAX_MS].
 * Each turn after the first is said without the wake word; Fridolin then takes no spoken yes or no
 * to an approval (GHSA-x5rx-wgx3-g77w), which still takes "Hey Frido".
 */
class Conversation(private val now: () -> Long = System::currentTimeMillis) {
    companion object {
        /** How long it listens for a follow-up once an answer is said. */
        const val FOLLOW_UP_MS = 8_000
        /** The pause that ends a turn: shorter than a clip's 1.5 s, since the next turn is a breath away. */
        const val SILENCE_MS = 1_000
        const val MAX_TURNS = 10
        const val MAX_MS = 5 * 60_000L

        private val STOP = setOf(
            "stop", "stopp", "stop it", "that's all", "thats all", "that is all", "thank you that's all", "goodbye", "bye", "end",
            "tschüss", "tschüs", "ende", "danke das war's", "danke das wars", "das war's", "das wars", "das ist alles", "auf wiedersehen",
        )

        /** Whether a transcript, whole, ends the conversation: "stop", "tschüss", "danke, das war's". */
        fun isStop(transcript: String): Boolean {
            val words = transcript.lowercase(Locale.ROOT).replace('’', '\'')
                .split(Regex("[^\\p{L}']+")).filter { it.isNotEmpty() }
            return words.isNotEmpty() && words.size <= 4 && words.joinToString(" ") in STOP
        }
    }

    private val started = now()

    /** Which turn is next: 0 is the one after the wake word. */
    var turn = 0
        private set

    /** The turn was answered: on to the next. */
    fun next() {
        turn++
    }

    /** No more turns: too many, or too long. */
    fun over() = turn >= MAX_TURNS || now() - started >= MAX_MS
}

/**
 * Barge-in: whether the owner talks over an answer being read, heard through a microphone with the
 * platform's echo canceller. What is left of the answer in the microphone sets a floor, learnt in
 * the first [warmFrames] and then followed (halfway up at once, slowly down); only [needMs] of
 * sound [factor] times above it counts as speech. shortcut: factor, needMs and minRms are a guess,
 * not measured on a phone; tune them on one.
 */
class BargeIn(
    private val factor: Double = 3.0,
    private val needMs: Int = 400,
    private val minRms: Double = 600.0,
    private val warmFrames: Int = 5,
) {
    private var floor = 0.0
    private var frames = 0
    private var loudMs = 0

    /** Takes one frame's RMS; true once the owner speaks over the answer. */
    fun frame(rms: Double): Boolean {
        if (++frames <= warmFrames) {
            floor = maxOf(floor, rms)
            return false
        }
        val loud = rms > maxOf(floor * factor, minRms)
        floor += (rms - floor) * (if (!loud && rms > floor) 0.5 else 0.02)
        loudMs = if (loud) loudMs + WakePolicy.FRAME_MS else 0
        return loudMs >= needMs
    }
}
