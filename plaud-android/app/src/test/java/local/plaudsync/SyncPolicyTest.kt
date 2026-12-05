package local.plaudsync

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

class SyncPolicyTest {
    private val min = 60_000L

    @Test
    fun modesReadBackAndUnknownIsSmart() {
        SyncMode.entries.forEach { assertEquals(it, SyncMode.of(it.key)) }
        assertEquals(SyncMode.SMART, SyncMode.of(null))
        assertEquals(SyncMode.SMART, SyncMode.of("often"))
        Trigger.entries.forEach { assertEquals(it, Trigger.of(it.key)) }
        assertEquals(Trigger.TIMER, Trigger.of(null))
    }

    @Test
    fun intervalPerMode() {
        assertNull(SyncPolicy.interval(SyncMode.INSTANT, 30, voice = false))
        assertNull(SyncPolicy.interval(SyncMode.INSTANT, 30, voice = true))
        assertEquals(10 * min, SyncPolicy.interval(SyncMode.SMART, 30, voice = false))
        assertEquals(30 * min, SyncPolicy.interval(SyncMode.INTERVAL, 30 * 60, voice = false))
    }

    @Test
    fun minutesAreClamped() {
        assertEquals(30_000L, SyncPolicy.interval(SyncMode.INTERVAL, 0, voice = false))
        assertEquals(30_000L, SyncPolicy.interval(SyncMode.INTERVAL, 29, voice = false))
        assertEquals(45_000L, SyncPolicy.interval(SyncMode.INTERVAL, 45, voice = false))
        assertEquals(240 * min, SyncPolicy.interval(SyncMode.INTERVAL, 100_000, voice = false))
    }

    @Test
    fun voiceModeChecksInAtLeastEveryTwoMinutes() {
        assertEquals(2 * min, SyncPolicy.interval(SyncMode.SMART, 30, voice = true))
        assertEquals(2 * min, SyncPolicy.interval(SyncMode.INTERVAL, 60 * 60, voice = true))
        assertEquals(2 * min, SyncPolicy.interval(SyncMode.INTERVAL, 120, voice = true))
    }

    @Test
    fun backoffFromTheThirtySecondMinimumDoublesUpToAnHour() {
        val waits = (0..9).map { SyncPolicy.backoff(SyncMode.INTERVAL, 30, voice = false, misses = it) / 1000 }
        assertEquals(listOf(30L, 30, 60, 120, 240, 480, 960, 1920, 3600, 3600), waits)
        // voice mode: at the interval, doubling up to ten minutes
        val v = (1..7).map { SyncPolicy.backoff(SyncMode.INTERVAL, 30, voice = true, misses = it) / 1000 }
        assertEquals(listOf(30L, 60, 120, 240, 480, 600, 600), v)
    }

    @Test
    fun backoffDoublesFromTheIntervalUpToAnHour() {
        val waits = (0..6).map { SyncPolicy.backoff(SyncMode.SMART, 30, voice = false, misses = it) / min }
        assertEquals(listOf(10L, 10, 20, 40, 60, 60, 60), waits)
    }

    @Test
    fun backoffNeverWaitsLessThanTheInterval() {
        assertEquals(240 * min, SyncPolicy.backoff(SyncMode.INTERVAL, SyncPolicy.MAX_SECONDS, voice = false, misses = 1))
        assertEquals(240 * min, SyncPolicy.backoff(SyncMode.INTERVAL, SyncPolicy.MAX_SECONDS, voice = false, misses = 9))
    }

    @Test
    fun backoffInInstantModeStartsAtThirtySecondsAndStopsAtTen() {
        val waits = (1..7).map { SyncPolicy.backoff(SyncMode.INSTANT, 30, voice = false, misses = it) / 1000 }
        assertEquals(listOf(30L, 60, 120, 240, 480, 600, 600), waits)
    }

    @Test
    fun backoffInVoiceModeStartsShortAndStopsAtTenMinutes() {
        SyncMode.entries.filter { it != SyncMode.INSTANT }.forEach { mode ->
            val waits = (1..6).map { SyncPolicy.backoff(mode, 30 * 60, voice = true, misses = it) / min }
            assertEquals(listOf(2L, 4, 8, 10, 10, 10), waits)
        }
    }

    @Test
    fun backoffDoesNotOverflow() {
        SyncMode.entries.forEach { mode ->
            listOf(31, 62, 1000, Int.MAX_VALUE).forEach { misses ->
                val w = SyncPolicy.backoff(mode, SyncPolicy.MAX_SECONDS, voice = false, misses = misses)
                assertTrue("$mode $misses: $w", w in 30_000L..SyncPolicy.MAX_SECONDS * 1000L)
            }
        }
    }

    @Test
    fun syncNowTimerAndSettingsAlwaysCheckIn() {
        SyncMode.entries.forEach { mode ->
            listOf(Trigger.SYNC_NOW, Trigger.TIMER, Trigger.SETTINGS, Trigger.IN_RANGE).forEach {
                assertTrue("$mode $it", SyncPolicy.checkInOn(it, mode, 0))
            }
        }
    }

    @Test
    fun openingTheAppChecksInOncePerMinute() {
        SyncMode.entries.forEach { mode ->
            assertFalse(SyncPolicy.checkInOn(Trigger.OPENED, mode, 59_000))
            assertTrue(SyncPolicy.checkInOn(Trigger.OPENED, mode, 60_000))
        }
    }

    @Test
    fun unlockAndChargingAreSmartEventsNotEveryNMinutes() {
        assertTrue(SyncPolicy.checkInOn(Trigger.CHARGING, SyncMode.SMART, min))
        assertFalse(SyncPolicy.checkInOn(Trigger.CHARGING, SyncMode.INTERVAL, 60 * min))
        assertTrue(SyncPolicy.checkInOn(Trigger.UNLOCKED, SyncMode.SMART, 5 * min))
        assertFalse(SyncPolicy.checkInOn(Trigger.UNLOCKED, SyncMode.SMART, 4 * min))
        assertFalse(SyncPolicy.checkInOn(Trigger.UNLOCKED, SyncMode.INTERVAL, 60 * min))
    }

    @Test
    fun advertChangesCountOnlyInSmartMode() {
        assertTrue(SyncPolicy.checkInOn(Trigger.ADVERT, SyncMode.SMART, min))
        assertFalse(SyncPolicy.checkInOn(Trigger.ADVERT, SyncMode.SMART, 30_000))
        assertFalse(SyncPolicy.checkInOn(Trigger.ADVERT, SyncMode.INTERVAL, 60 * min))
        assertFalse(SyncPolicy.checkInOn(Trigger.ADVERT, SyncMode.INSTANT, 60 * min))
    }

    @Test
    fun theLinkStaysOnlyInInstantModeWhileRecordingOrToUnpair() {
        assertTrue(SyncPolicy.stayConnected(SyncMode.INSTANT, recording = false, unpairing = false))
        assertFalse(SyncPolicy.stayConnected(SyncMode.SMART, recording = false, unpairing = false))
        assertFalse(SyncPolicy.stayConnected(SyncMode.INTERVAL, recording = false, unpairing = false))
        assertTrue(SyncPolicy.stayConnected(SyncMode.SMART, recording = true, unpairing = false))
        assertTrue(SyncPolicy.stayConnected(SyncMode.INTERVAL, recording = false, unpairing = true))
    }

    @Test
    fun watchWhenAwayOrSmart() {
        assertTrue(SyncPolicy.watch(SyncMode.SMART, away = false))
        assertFalse(SyncPolicy.watch(SyncMode.INTERVAL, away = false))
        assertFalse(SyncPolicy.watch(SyncMode.INSTANT, away = false))
        SyncMode.entries.forEach { assertTrue(SyncPolicy.watch(it, away = true)) }
    }

    @Test
    fun changedBytes() {
        assertEquals(emptyList<Int>(), SyncPolicy.changedBytes(byteArrayOf(1, 2), byteArrayOf(1, 2)))
        assertEquals(listOf(1), SyncPolicy.changedBytes(byteArrayOf(1, 2, 3), byteArrayOf(1, 9, 3)))
        assertEquals(listOf(2, 3), SyncPolicy.changedBytes(byteArrayOf(1, 2), byteArrayOf(1, 2, 3, 4)))
    }

    @Test
    fun advertSignalIsTrustedUntilItProvesNoise() {
        var s = AdvertSignal()
        assertTrue(s.trusted)
        s = s.tried(false).tried(false)
        assertTrue(s.trusted) // two tries are not enough to tell
        s = s.tried(false)
        assertFalse(s.trusted)
        assertEquals(s, s.tried(true)) // no longer tried, so it never comes back by chance
    }

    @Test
    fun advertSignalThatHitsStaysTrusted() {
        var s = AdvertSignal()
        repeat(10) { s = s.tried(it % 2 == 0) }
        assertTrue(s.trusted)
        assertEquals(AdvertSignal(10, 5), s)
        s = s.tried(false)
        assertFalse(s.trusted)
    }

    @Test
    fun staleLinkIsAnSdkLinkWeDoNotUse() {
        assertTrue(SyncPolicy.staleLink(sdkConnected = true, connected = false, connecting = false))
        assertFalse(SyncPolicy.staleLink(sdkConnected = true, connected = true, connecting = false))
        assertFalse(SyncPolicy.staleLink(sdkConnected = true, connected = false, connecting = true))
        assertFalse(SyncPolicy.staleLink(sdkConnected = false, connected = false, connecting = false))
    }

    @Test
    fun connectStateTwoIsAFailureNotAndroidsConnected() {
        assertEquals("the SDK's connect attempt failed", SyncPolicy.connectState(2))
    }

    @Test
    fun onlyWhatWasSavedIsDeletedOnThePin() {
        assertEquals(listOf(2L), SyncPolicy.deletable(listOf(1, 2, 3), setOf(2, 9)))
        assertEquals(emptyList<Long>(), SyncPolicy.deletable(listOf(1, 2, 3), emptySet()))
    }

    @Test
    fun whatWaitsOnThePinIsFetchedOnceOldestFirst() {
        assertEquals(listOf(1L, 4L), SyncPolicy.fresh(listOf(4, 3, 2, 1, 4), setOf(2), setOf(3)))
        assertEquals(emptyList<Long>(), SyncPolicy.fresh(listOf(1, 2), setOf(1), listOf(2)))
    }

    @Test
    fun noRecordingIsBothDeletableAndFresh() {
        val on = listOf(1L, 2L, 3L)
        val synced = setOf(2L)
        assertTrue(SyncPolicy.deletable(on, synced).none { it in SyncPolicy.fresh(on, synced, emptyList()) })
    }

    @Test
    fun aCheckInAfterAFailedConnectUsesTheSdkScan() {
        assertFalse(SyncPolicy.sdkScanNext(0))
        assertTrue(SyncPolicy.sdkScanNext(1))
    }

    @Test
    fun overdueIsADurationNotTheDeadline() {
        val next = 1_796_225_949_284L
        assertNull(SyncPolicy.overdueBy(next + 5 * min, next)) // within grace
        assertNull(SyncPolicy.overdueBy(next + 99 * min, 0)) // nothing planned
        assertEquals(7 * min, SyncPolicy.overdueBy(next + 7 * min, next))
    }

    @Test
    fun audioGoesAlongOnlyWithRecordingsLongerThanTheThreshold() {
        fun talk(end: String) = "[00:00 - 00:04] Speaker 1: Hi.\n[00:04 - $end] Speaker 2: Bye.\n"
        assertEquals(63 * 60 + 10, SyncPolicy.transcriptSeconds(talk("63:10")))
        assertEquals(3600 + 5, SyncPolicy.transcriptSeconds(talk("01:00:05")))
        assertNull(SyncPolicy.transcriptSeconds("no timestamps here"))
        val five = SyncPolicy.DEFAULT_AUDIO_MINUTES
        assertEquals(5, five)
        assertFalse(SyncPolicy.wantsAudio(talk("04:59"), five))
        assertFalse(SyncPolicy.wantsAudio(talk("05:00"), five)) // 5 minutes or less: transcript only
        assertTrue(SyncPolicy.wantsAudio(talk("05:01"), five))
        assertFalse(SyncPolicy.wantsAudio("no timestamps here", five))
    }

    @Test
    fun theAudioThresholdIsConfigurable() {
        assertFalse(SyncPolicy.wantsAudio("[00:00 - 12:00] Speaker 1: Hi.", 15))
        assertTrue(SyncPolicy.wantsAudio("[00:00 - 12:00] Speaker 1: Hi.", 10))
        assertEquals(1, SyncPolicy.audioMinutes(0))
        assertEquals(SyncPolicy.MAX_AUDIO_MINUTES, SyncPolicy.audioMinutes(999_999))
    }
}
