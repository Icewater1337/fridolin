package local.plaudsync

import com.google.gson.JsonElement
import com.google.gson.JsonParser

/** What runs ask the owner, as GET /api/app/questions answers it (docs/APP.md, "Questions"). Pure. */
object Questions {
    data class Ask(val id: String, val source: String, val text: String)

    private fun JsonElement?.str() = this?.takeIf { it.isJsonPrimitive }?.asString

    /** The open asks in an answer of /api/app/questions; none for one it cannot read. */
    fun open(json: String): List<Ask> = runCatching {
        JsonParser.parseString(json).asJsonObject.getAsJsonArray("open")?.mapNotNull { e ->
            val o = e.takeIf { it.isJsonObject }?.asJsonObject ?: return@mapNotNull null
            val id = o.get("id").str() ?: return@mapNotNull null
            Ask(id, o.get("source").str().orEmpty(), o.get("text").str().orEmpty())
        }.orEmpty()
    }.getOrDefault(emptyList())

    /** The asks of [open] not notified yet: each ask notifies once. */
    fun fresh(open: List<Ask>, notified: Set<String>) = open.filter { it.id !in notified }

    /** The session's binding as WebView.evaluateJavascript hands back a string: a JSON string, or null. */
    fun jsString(result: String?): String? = runCatching {
        JsonParser.parseString(result ?: return null).takeIf { it.isJsonPrimitive }?.asString
    }.getOrNull()?.takeIf { it.isNotEmpty() }
}
