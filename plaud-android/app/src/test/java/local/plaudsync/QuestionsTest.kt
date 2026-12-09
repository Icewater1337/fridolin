package local.plaudsync

import org.junit.Assert.assertEquals
import org.junit.Assert.assertNull
import org.junit.Test

class QuestionsTest {
    private val answer = """{"open":[
        {"id":"12","kind":"question","source":"agent nightly","text":"Merge it?","options":["yes","no"],"status":"pending","asked":"2026-12-09T10:00:00Z"},
        {"id":"fride:7","kind":"fride","source":"FrIDE #7","text":"Which branch?","options":[],"status":"pending","asked":"2026-12-09T10:01:00Z"},
        {"kind":"question","text":"no id"},
        {"id":"13","source":null,"text":null}
      ],"answered":[{"id":"9","source":"x","text":"old"}]}"""

    @Test
    fun readsTheOpenAsks() {
        assertEquals(
            listOf(
                Questions.Ask("12", "agent nightly", "Merge it?"),
                Questions.Ask("fride:7", "FrIDE #7", "Which branch?"),
                Questions.Ask("13", "", ""),
            ),
            Questions.open(answer),
        )
    }

    @Test
    fun anUnreadableAnswerHasNone() {
        assertEquals(emptyList<Questions.Ask>(), Questions.open("<html>"))
        assertEquals(emptyList<Questions.Ask>(), Questions.open("""{"open":null}"""))
    }

    @Test
    fun eachAskNotifiesOnce() {
        val open = Questions.open(answer)
        assertEquals(listOf("fride:7", "13"), Questions.fresh(open, setOf("12", "5")).map { it.id })
    }

    @Test
    fun theBindingComesAsAJsonString() {
        assertEquals("abc", Questions.jsString("\"abc\""))
        assertNull(Questions.jsString("null"))
        assertNull(Questions.jsString("\"\""))
        assertNull(Questions.jsString(null))
    }
}
