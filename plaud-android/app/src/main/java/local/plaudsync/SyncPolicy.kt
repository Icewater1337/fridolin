package local.plaudsync

/**
 * How the app reaches the NotePin (docs/PLAUD.md, "The pin's battery"). The pin tells the app
 * nothing while it is not connected: its advertisement carries who it is, never whether it
 * records or holds files. So a link that stays up costs the pin its sleep, and anything else
 * means checking in now and then.
 */
enum class SyncMode(val key: String) {
    /** The link stays up: a recording is off the pin seconds after it stops. */
    INSTANT("instant"),
    /** Checks in every [SyncPolicy.SMART_MINUTES], and at once on the events in [SyncPolicy.checkInOn]. */
    SMART("smart"),
    /** Checks in every N seconds, and when the app is opened or asked to. */
    INTERVAL("interval");

    companion object {
        fun of(key: String?) = entries.firstOrNull { it.key == key } ?: SMART
    }
}

/** What can start a check-in before its time. */
enum class Trigger(val key: String) {
    TIMER("timer"),
    /** The app's screen was opened. */
    OPENED("opened"),
    /** Fetch now, in the app or the notification: always, at once. */
    SYNC_NOW("sync_now"),
    /** The phone was plugged in. */
    CHARGING("charging"),
    /** The phone was unlocked. */
    UNLOCKED("unlocked"),
    /** The pin, away after check-ins that missed it, is seen again. */
    IN_RANGE("in_range"),
    /** The pin's advertisement changed while it was not connected (see [AdvertSignal]). */
    ADVERT("advert"),
    /** The sync setting changed. */
    SETTINGS("settings");

    companion object {
        fun of(key: String?) = entries.firstOrNull { it.key == key } ?: TIMER
    }
}

/** When to check in, how long to back off, and when to let the pin go. Pure, so it is tested on the JVM. */
object SyncPolicy {
    const val SMART_MINUTES = 10
    /** While voice mode is on a recorded question should not wait long: check in at least this often. */
    const val VOICE_MINUTES = 2
    /** The "every N" setting is kept in seconds: 30 s up to 4 h, default 30 min. */
    const val MIN_SECONDS = 30
    const val MAX_SECONDS = 240 * 60
    const val DEFAULT_SECONDS = 30 * 60

    /** In instant mode a lost link is sought again after this, doubling up to [INSTANT_BACKOFF_CAP_MS]. */
    const val INSTANT_RETRY_MS = 30_000L
    const val INSTANT_BACKOFF_CAP_MS = 10 * 60_000L
    /** Check-ins that keep missing the pin double their wait up to this (or the interval, if longer). */
    const val BACKOFF_CAP_MS = 60 * 60_000L
    /** With voice mode on a question should not wait an hour: the wait stops doubling here. */
    const val VOICE_BACKOFF_CAP_MS = 10 * 60_000L
    /** A link that dropped mid-sync (out of range for a moment, say) is tried again after this. */
    const val DROPPED_RETRY_MS = 30_000L

    /** Unlocking the phone checks in only if the last check-in is at least this old. */
    const val UNLOCK_GAP_MS = 5 * 60_000L
    /** Opening the app, plugging in or an advertisement change: at most one check-in per this. */
    const val EVENT_GAP_MS = 60_000L

    fun seconds(n: Int) = n.coerceIn(MIN_SECONDS, MAX_SECONDS)

    /** Audio goes to Fridolin with a recording longer than this many minutes (docs/PLAUD.md, "Audio"). */
    const val DEFAULT_AUDIO_MINUTES = 5
    const val MAX_AUDIO_MINUTES = 24 * 60
    /** Passes that may fail to upload a recording's audio before its transcript goes without it. */
    const val AUDIO_TRIES = 3

    fun audioMinutes(n: Int) = n.coerceIn(1, MAX_AUDIO_MINUTES)

    private val segmentEnd = Regex("""(?m)^\[[0-9:]+ - ([0-9:]+)]""")

    /** The recording's length in seconds: the end of the last "[mm:ss - mm:ss]" line of its transcript; null without one. */
    fun transcriptSeconds(transcript: String): Int? = segmentEnd.findAll(transcript).lastOrNull()?.groupValues?.get(1)
        ?.split(':')?.fold(0) { acc, part -> acc * 60 + (part.toIntOrNull() ?: return null) }

    /** Whether the audio goes along: only a recording longer than [minutes] (so 5 minutes exactly is transcript only). */
    fun wantsAudio(transcript: String, minutes: Int) = (transcriptSeconds(transcript) ?: 0) > minutes * 60

    /** Time between check-ins while the pin is in range; null in instant mode, where the link stays. */
    fun interval(mode: SyncMode, seconds: Int, voice: Boolean): Long? {
        val s = when (mode) {
            SyncMode.INSTANT -> return null
            SyncMode.SMART -> SMART_MINUTES * 60
            SyncMode.INTERVAL -> seconds(seconds)
        }
        return (if (voice) minOf(s, VOICE_MINUTES * 60) else s) * 1000L
    }

    /**
     * The wait before the next try after [misses] tries in a row found no pin (0: none missed):
     * the interval (instant mode: [INSTANT_RETRY_MS]), doubled for each miss after the first,
     * never more than the cap (in voice mode [VOICE_BACKOFF_CAP_MS]). The pin coming back in range
     * ends the wait early ([Trigger.IN_RANGE]).
     */
    fun backoff(mode: SyncMode, seconds: Int, voice: Boolean, misses: Int): Long {
        val base = interval(mode, seconds, voice) ?: INSTANT_RETRY_MS
        val cap = when {
            mode == SyncMode.INSTANT -> INSTANT_BACKOFF_CAP_MS
            voice -> maxOf(VOICE_BACKOFF_CAP_MS, base)
            else -> maxOf(BACKOFF_CAP_MS, base)
        }
        val doublings = (misses - 1).coerceIn(0, 30)
        return if (base > cap shr doublings) cap else base shl doublings
    }

    /** Whether [trigger] starts a check-in now, the last one having started [sinceLastMs] ago. */
    fun checkInOn(trigger: Trigger, mode: SyncMode, sinceLastMs: Long): Boolean = when (trigger) {
        Trigger.TIMER, Trigger.SYNC_NOW, Trigger.IN_RANGE, Trigger.SETTINGS -> true
        Trigger.OPENED -> sinceLastMs >= EVENT_GAP_MS
        Trigger.CHARGING -> mode != SyncMode.INTERVAL && sinceLastMs >= EVENT_GAP_MS
        Trigger.UNLOCKED -> mode != SyncMode.INTERVAL && sinceLastMs >= UNLOCK_GAP_MS
        Trigger.ADVERT -> mode == SyncMode.SMART && sinceLastMs >= EVENT_GAP_MS
    }

    /**
     * Whether the link stays once nothing is left to download: in instant mode, and while the pin
     * records, since it is awake then anyway and the stop is seen at once.
     */
    fun stayConnected(mode: SyncMode, recording: Boolean, unpairing: Boolean) =
        mode == SyncMode.INSTANT || recording || unpairing

    /** Whether the app watches for the pin with its own low-power scan while it is not connected. */
    fun watch(mode: SyncMode, away: Boolean) = away || mode == SyncMode.SMART

    /** The SDK's link is up while the app neither uses nor builds one: a leak (see SyncService.closeStaleLink). */
    fun staleLink(sdkConnected: Boolean, connected: Boolean, connecting: Boolean) = sdkConnected && !connected && !connecting

    /** What the SDK's bleConnectState values mean (not Android's BluetoothProfile states). */
    fun connectState(state: Int) = when (state) {
        0 -> "disconnected"
        1 -> "GATT link up"
        2 -> "the SDK's connect attempt failed"
        else -> "unknown"
    }

    /**
     * After a connect that failed or timed out with the pin in sight, the next check-in goes through
     * the SDK's own scan and the device object it builds, not the app's cached one: whatever the
     * cached object or the SDK kept from the failed attempt is then not reused.
     */
    fun sdkScanNext(connectFails: Int) = connectFails > 0

    /** How long past its planned time the next check-in is, beyond [grace]; null when none is planned (0) or it is not late. */
    fun overdueBy(now: Long, nextCheckIn: Long, grace: Long = 5 * 60_000L): Long? =
        if (nextCheckIn > 0 && now > nextCheckIn + grace) now - nextCheckIn else null

    /**
     * What may be deleted on the pin: only what the app saved before (the synced set is written
     * after the file is safe on the phone, see SyncService.onExported). Nothing else is ever deleted.
     */
    fun deletable(onDevice: List<Long>, synced: Set<Long>) = onDevice.filter { it in synced }

    /** What still has to be fetched: on the pin, not saved, and not already being fetched or queued ([busy]); oldest first, once each. */
    fun fresh(onDevice: List<Long>, synced: Set<Long>, busy: Collection<Long>) =
        onDevice.filter { it !in synced && it !in busy }.distinct().sorted()

    /** The positions at which two advertisements differ (a length change counts from the shorter end). */
    fun changedBytes(old: ByteArray, new: ByteArray): List<Int> =
        (0 until maxOf(old.size, new.size)).filter { i -> old.getOrNull(i) != new.getOrNull(i) }
}

/**
 * Whether a change in the pin's advertisement means something. Plaud documents no such signal,
 * so the app finds out: a check-in an advertisement change started is a hit when it found a new
 * recording or one in progress. After [TRIES] tries, the change counts only while at least half
 * of the tries were hits; after that it is no longer tried (until the pin is paired again).
 */
data class AdvertSignal(val tries: Int = 0, val hits: Int = 0) {
    val trusted get() = tries < TRIES || hits * 2 >= tries

    fun tried(hit: Boolean) = if (!trusted) this else AdvertSignal(tries + 1, hits + if (hit) 1 else 0)

    companion object {
        const val TRIES = 3
    }
}
