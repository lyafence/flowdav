package com.flowdav.app

import java.net.URI
import java.net.URLDecoder
import java.util.Base64

/**
 * Text import payloads (flowdav:// link or JSON config). Android-free so the
 * regression-prone decode path is covered by JVM tests.
 */
internal object ConfigImport {

    fun decodeText(text: String): ByteArray? {
        val trimmed = text.trim()
        if (trimmed.isEmpty()) return null
        return runCatching {
            when {
                trimmed.startsWith("flowdav://") -> {
                    val data = queryParameter(trimmed, "data") ?: return null
                    Base64.getUrlDecoder().decode(data)
                }

                trimmed.startsWith("{") -> trimmed.toByteArray(Charsets.UTF_8)

                else -> null
            }
        }.getOrNull()
    }

    private fun queryParameter(uri: String, name: String): String? {
        val query = URI(uri).rawQuery ?: return null
        val value = query.split('&')
            .firstOrNull { it.substringBefore('=') == name }
            ?.substringAfter('=', "")
            ?: return null
        return URLDecoder.decode(value, Charsets.UTF_8.name())
    }

    /** The tool's encrypted-config convention; other binary shares are rejected. */
    fun looksLikeEncryptedConfig(name: String?): Boolean = name?.lowercase()?.endsWith(".enc") == true
}

/**
 * Chooses the import payload for a file received via ACTION_SEND. Valid UTF-8
 * is text and must go through the link/JSON decoder; invalid UTF-8 is a binary
 * encrypted config and must not round-trip through a String.
 */
internal object SharedImport {

    fun choose(bytes: ByteArray, decodeText: (String) -> ByteArray?, allowBinary: Boolean): ByteArray? {
        val text = String(bytes, Charsets.UTF_8)
        if (!bytes.contentEquals(text.toByteArray(Charsets.UTF_8))) {
            return if (allowBinary) bytes else null
        }
        return decodeText(text)
    }
}
