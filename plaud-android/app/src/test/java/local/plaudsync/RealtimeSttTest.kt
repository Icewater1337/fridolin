package local.plaudsync

import org.junit.Assert.assertEquals
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test
import java.util.Base64

class RealtimeSttTest {
    @Test
    fun theUrlNamesTheModelTheTokenAndTheAudio() {
        assertEquals(
            "wss://api.elevenlabs.io/v1/speech-to-text/realtime?model_id=scribe_v2_realtime&token=sutkn_a%2Bb" +
                "&audio_format=pcm_16000&commit_strategy=manual",
            RealtimeStt.url("sutkn_a+b", "scribe_v2_realtime"),
        )
    }

    @Test
    fun aChunkIsLittleEndianPcmInBase64() {
        val msg = RealtimeStt.chunk(shortArrayOf(1, -2))
        val b64 = Base64.getEncoder().encodeToString(byteArrayOf(1, 0, -2, -1))
        assertEquals("{\"message_type\":\"input_audio_chunk\",\"audio_base_64\":\"$b64\",\"commit\":false,\"sample_rate\":16000}", msg)
        assertTrue(RealtimeStt.chunk(ShortArray(0), commit = true).contains("\"audio_base_64\":\"\",\"commit\":true"))
    }

    @Test
    fun theTurnIsWhatWasCommittedAfterTheCommit() {
        val s = RealtimeStt.Session()
        s.on("session_started", null, null)
        s.on("partial_transcript", "wie wird", null)
        assertEquals("wie wird", s.partial)
        s.on("committed_transcript", "Wie wird", null) // committed on its own before ours: kept
        s.commitSent()
        s.on("committed_transcript", " das Wetter? ", null)
        assertEquals("Wie wird das Wetter?", s.await(100))
        // The server closing after it changes nothing.
        s.fail("closed (1000 )")
        assertEquals("Wie wird das Wetter?", s.await(100))
    }

    @Test
    fun anErrorOrNoTranscriptInTimeIsNoTurn() {
        val s = RealtimeStt.Session()
        s.commitSent()
        s.on("auth_error", null, "token expired")
        assertNull(s.await(100))
        assertEquals("token expired", s.error)
        val t = RealtimeStt.Session()
        t.commitSent()
        assertNull(t.await(10))
        // Nothing said: an empty transcript, not a failure.
        val u = RealtimeStt.Session()
        u.commitSent()
        u.on("committed_transcript", "", null)
        assertEquals("", u.await(100))
    }
}
