package local.plaudsync

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

class ConversationTest {
    @Test
    fun aStopPhraseEndsItOnlyWhenItIsAllThatWasSaid() {
        for (s in listOf("Stop.", "stopp", "Tschüss!", "Danke, das war's.", "danke das war’s", "That's all.", "Goodbye")) {
            assertTrue(s, Conversation.isStop(s))
        }
        for (s in listOf("", "Stop the timer at five", "Was ist das Ende vom Film?", "Tschüss sagen zu Oma, erinnere mich")) {
            assertFalse(s, Conversation.isStop(s))
        }
    }

    @Test
    fun itEndsAfterTheLastTurnOrItsLength() {
        var now = 0L
        val c = Conversation { now }
        assertEquals(0, c.turn)
        repeat(Conversation.MAX_TURNS - 1) { c.next() }
        assertFalse(c.over())
        c.next()
        assertTrue(c.over())
        val d = Conversation { now }
        now += Conversation.MAX_MS
        assertTrue(d.over())
    }

    @Test
    fun bargeInIsSpeechWellAboveTheAnswersOwnEcho() {
        val b = BargeIn()
        // The answer leaking into the microphone, however loud, follows the floor up.
        repeat(20) { assertFalse(b.frame(1500.0)) }
        repeat(20) { assertFalse(b.frame(2500.0)) }
        // A short knock is none.
        assertFalse(b.frame(20000.0))
        assertFalse(b.frame(2500.0))
        // The owner talking over it, for 400 ms.
        repeat(3) { assertFalse(b.frame(12000.0)) }
        assertTrue(b.frame(12000.0))
    }

    @Test
    fun aQuietRoomNeedsMoreThanANoiseToBargeIn() {
        val b = BargeIn()
        repeat(10) { assertFalse(b.frame(300.0)) }
        repeat(10) { assertFalse(b.frame(550.0)) } // below the minimum level
    }
}
