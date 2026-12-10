package local.plaudsync

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

class AppLinkTest {
    @Test
    fun dashboardLinkGivesOriginAndCode() {
        val l = AppLink.parse("Sign in: https://fridolin-core.example.ts.net/#login=abc_DEF-123 (valid 10 min)")!!
        assertEquals("https://fridolin-core.example.ts.net", l.origin)
        assertEquals("abc_DEF-123", l.code)
        assertEquals("https://fridolin-core.example.ts.net/app/#login=abc_DEF-123", l.url())
    }

    @Test
    fun keepsPortAndPlainHttp() {
        val l = AppLink.parse("http://fridolin-core.example.ts.net:8765/app/#chat")!!
        assertEquals("http://fridolin-core.example.ts.net:8765", l.origin)
        assertNull(l.code)
        assertEquals("http://fridolin-core.example.ts.net:8765/app/#questions", l.url("questions"))
    }

    @Test
    fun refusesWhatIsNoWebLink() {
        assertNull(AppLink.parse(null))
        assertNull(AppLink.parse("no link here"))
        assertNull(AppLink.parse("javascript:alert(1)"))
        assertNull(AppLink.parse("https://user:pw@example.com/"))
    }

    @Test
    fun oddCodesAreDropped() {
        assertNull(AppLink.parse("https://example.com/#login=a\"b")?.code)
    }

    @Test
    fun sameOriginComparesSchemeHostAndPort() {
        val o = "https://fridolin-core.example.ts.net"
        assertTrue(AppLink.sameOrigin("https://fridolin-core.example.ts.net/app/#chat", o))
        assertFalse(AppLink.sameOrigin("http://fridolin-core.example.ts.net/app/", o))
        assertFalse(AppLink.sameOrigin("https://fridolin-core.example.ts.net:444/", o))
        assertFalse(AppLink.sameOrigin("https://github.com/x", o))
        assertFalse(AppLink.sameOrigin("fridolin-app://plaud", o))
    }
}
