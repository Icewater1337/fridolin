package local.plaudsync

import java.net.URI

/**
 * Where the app finds Fridolin's web app (docs/APP.md): the core's address, learnt from the
 * sign-in link `!dashboard` sends (`https://<core>/#login=CODE`), shared to the app or pasted.
 * Pure, so the JVM tests check it.
 */
data class AppLink(val origin: String, val code: String?) {
    /** The web app's address: signing in with the link's code, else at [tab]. */
    fun url(tab: String = "chat") = if (code != null) "$origin/app/#login=$code" else "$origin/app/#$tab"

    companion object {
        /**
         * The first http(s) link in [text] (a shared message may carry words around it) as an
         * origin and the login code of its `#login=`, or null. Plain http only for a tailnet
         * address without certificates; the scheme, host and port are kept as given.
         */
        fun parse(text: String?): AppLink? {
            val raw = Regex("""https?://\S+""").find(text ?: return null)?.value ?: return null
            val u = runCatching { URI(raw.trimEnd('.', ',', ')', '>')) }.getOrNull() ?: return null
            val host = u.host ?: return null
            if (u.scheme != "https" && u.scheme != "http") return null
            if (u.userInfo != null) return null
            val origin = u.scheme + "://" + host + if (u.port > 0) ":${u.port}" else ""
            val code = u.rawFragment?.takeIf { it.startsWith("login=") }?.removePrefix("login=")?.takeIf { it.matches(Regex("[A-Za-z0-9_%-]+")) }
            return AppLink(origin, code)
        }

        /** Whether [url] is on [origin] (scheme, host and port), so the app shows it itself. */
        fun sameOrigin(url: String?, origin: String): Boolean {
            val u = runCatching { URI(url ?: return false) }.getOrNull() ?: return false
            val o = parse(origin) ?: return false
            return u.host != null && parse("${u.scheme}://${u.host}${if (u.port > 0) ":${u.port}" else ""}")?.origin == o.origin
        }
    }
}
