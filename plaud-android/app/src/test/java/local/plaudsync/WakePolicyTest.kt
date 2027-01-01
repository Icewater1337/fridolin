package local.plaudsync

import local.plaudsync.WakePolicy.Endpointer.State
import org.junit.Assert.assertArrayEquals
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test
import java.nio.ByteBuffer
import java.nio.ByteOrder

class WakePolicyTest {
    private fun frame(level: Int) = ShortArray(WakePolicy.FRAME) { if (it % 2 == 0) level.toShort() else (-level).toShort() }
    private val quiet = 50.0
    private val speech = 3000.0

    @Test
    fun rmsOfASquareWaveIsItsLevel() {
        assertEquals(1000.0, WakePolicy.rms(frame(1000)), 0.01)
        assertEquals(0.0, WakePolicy.rms(ShortArray(0)), 0.0)
    }

    @Test
    fun theGateFeedsTheDetectorOnlyAroundSoundWithItsPreRoll() {
        val gate = WakePolicy.Gate(preRollFrames = 3, holdFrames = 2)
        var resets = 0
        repeat(10) { assertTrue(gate.frame(frame(50)) { resets++ }.isEmpty()) }
        val loud = frame(3000)
        val fed = gate.frame(loud) { resets++ }
        assertEquals(4, fed.size) // three frames of pre-roll and the loud one
        assertTrue(fed.last() === loud)
        assertEquals(1, gate.frame(frame(50)) { resets++ }.size) // held open
        assertTrue(gate.open)
        gate.frame(frame(50)) { resets++ }
        assertFalse(gate.open)
        assertEquals(1, resets)
    }

    @Test
    fun aRecordingEndsAfterSilenceOnceSpeechWasHeard() {
        val e = WakePolicy.Endpointer(silenceMs = 1000, noSpeechMs = 3000, maxMs = 60_000)
        repeat(5) { assertEquals(State.RECORDING, e.frame(speech)) }
        repeat(9) { assertEquals(State.RECORDING, e.frame(quiet)) }
        assertEquals(State.DONE, e.frame(quiet))
    }

    @Test
    fun aPauseShorterThanTheSilenceKeepsRecording() {
        val e = WakePolicy.Endpointer(silenceMs = 1000, noSpeechMs = 3000, maxMs = 60_000)
        repeat(5) { e.frame(speech) }
        repeat(8) { e.frame(quiet) }
        repeat(5) { assertEquals(State.RECORDING, e.frame(speech)) }
        repeat(9) { assertEquals(State.RECORDING, e.frame(quiet)) }
        assertEquals(State.DONE, e.frame(quiet))
    }

    @Test
    fun noSpeechAfterTheWakeWordDropsTheRecording() {
        val e = WakePolicy.Endpointer(silenceMs = 1000, noSpeechMs = 3000, maxMs = 60_000)
        e.frame(speech) // a click is not speech
        repeat(28) { assertEquals(State.RECORDING, e.frame(quiet)) }
        assertEquals(State.EMPTY, e.frame(quiet))
    }

    @Test
    fun aRecordingStopsAtItsLongest() {
        val e = WakePolicy.Endpointer(silenceMs = 1000, noSpeechMs = 3000, maxMs = 2000)
        repeat(19) { assertEquals(State.RECORDING, e.frame(speech)) }
        assertEquals(State.DONE, e.frame(speech))
    }

    @Test
    fun steadyNoiseIsNotSpeech() {
        val noise = WakePolicy.Noise()
        repeat(200) { noise.loud(800.0) } // a fan, a car
        assertFalse(noise.loud(900.0))
        assertTrue(noise.loud(5000.0))
    }

    @Test
    fun theWavHeaderDescribes16kMono16Bit() {
        val h = ByteBuffer.wrap(WakePolicy.wavHeader(32000)).order(ByteOrder.LITTLE_ENDIAN)
        assertArrayEquals("RIFF".toByteArray(), ByteArray(4).also { h.get(0, it) })
        assertEquals(36 + 32000, h.getInt(4))
        assertEquals(1, h.getShort(22).toInt()) // mono
        assertEquals(16000, h.getInt(24))
        assertEquals(32000, h.getInt(28)) // byte rate, which Fridolin reads the length from
        assertEquals(16, h.getShort(34).toInt())
        assertEquals(32000, h.getInt(40))
    }

    @Test
    fun aRecordingIsNamedByItsStartAsFridolinExpects() {
        assertTrue(Regex("""\d{4}-\d{2}-\d{2}_\d{2}-\d{2}-\d{2}""").matches(WakePolicy.name(System.currentTimeMillis())))
    }

    @Test
    fun aQuestionIdIsOneFridolinTakesAndTheSameOnARetry() {
        val name = WakePolicy.name(System.currentTimeMillis())
        // Fridolin's voiceIDRE (internal/plaud/voice.go)
        assertTrue(Regex("""[A-Za-z0-9_-]{16,64}""").matches(WakePolicy.questionId(name)))
        assertEquals(WakePolicy.questionId(name), WakePolicy.questionId(name))
    }

    @Test
    fun theDefaultPauseEndsAQuestionAfterOneAndAHalfSeconds() {
        val e = WakePolicy.Endpointer()
        repeat(5) { assertEquals(State.RECORDING, e.frame(speech)) }
        repeat(14) { assertEquals(State.RECORDING, e.frame(quiet)) }
        assertEquals(State.DONE, e.frame(quiet))
    }

    @Test
    fun onlyARecordingThatEndedAfterSpeechIsSent() {
        assertTrue(WakePolicy.send(State.DONE))
        assertFalse(WakePolicy.send(State.EMPTY))
        assertFalse(WakePolicy.send(State.RECORDING)) // cut off by Stop or a lost microphone: a half question
    }
}
