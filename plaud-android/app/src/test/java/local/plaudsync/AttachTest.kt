package local.plaudsync

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Test

class AttachTest {
    @Test
    fun fileNameCannotBreakOutOfItsHeader() {
        val h = Attach.fileHeader("B", "a\"b\r\nX-Evil: 1\\.png")
        // One Content-Disposition line, the name closed once.
        assertEquals(1, h.lines().count { it.startsWith("Content-Disposition") })
        assertFalse(h.contains("\nX-Evil"))
        assertEquals("--B\r\nContent-Disposition: form-data; name=\"file\"; filename=\"a'b  X-Evil: 1_.png\"\r\n" +
            "Content-Type: application/octet-stream\r\n\r\n", h)
    }

    @Test
    fun captionAndEndMarker() {
        assertEquals("--B\r\nContent-Disposition: form-data; name=\"text\"\r\n\r\nhi\r\n", Attach.textPart("B", "hi"))
        assertEquals("--B--\r\n", Attach.end("B"))
    }
}
