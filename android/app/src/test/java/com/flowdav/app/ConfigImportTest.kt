package com.flowdav.app

import java.util.Base64
import org.junit.Assert.assertArrayEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

/**
 * Covers the payload-choice regression: a text file shared through
 * ACTION_SEND must still go through the link/JSON decoder, while a binary
 * encrypted config must stay raw.
 */
class ConfigImportTest {

    @Test
    fun `decodes flowdav link with unpadded base64url`() {
        val payload = byteArrayOf(0x1F, 0x8B.toByte(), 0x00, 0xFF.toByte())
        val link = "flowdav://import?data=" +
            Base64.getUrlEncoder().withoutPadding().encodeToString(payload)

        assertArrayEquals(payload, ConfigImport.decodeText(link))
    }

    @Test
    fun `accepts json text`() {
        val json = """{"enc_key":"x"}""".toByteArray()

        assertArrayEquals(json, ConfigImport.decodeText(String(json)))
    }

    @Test
    fun `rejects unrelated text`() {
        assertNull(ConfigImport.decodeText("hello"))
    }

    @Test
    fun `rejects malformed link`() {
        assertNull(ConfigImport.decodeText("flowdav://import?data=%zz"))
    }

    @Test
    fun `binary enc payload stays raw`() {
        val binary = byteArrayOf(0x1F, 0x8B.toByte(), 0x00, 0xFF.toByte())

        assertArrayEquals(
            binary,
            SharedImport.choose(binary, { error("must not decode binary") }, allowBinary = true)
        )
    }

    @Test
    fun `binary json enc payload starting with a brace stays raw`() {
        val binary = byteArrayOf('{'.code.toByte(), 0xFF.toByte(), 0x00)

        assertArrayEquals(
            binary,
            SharedImport.choose(binary, { error("must not decode binary") }, allowBinary = true)
        )
    }

    @Test
    fun `arbitrary binary is rejected`() {
        val binary = byteArrayOf(0x1F, 0x8B.toByte(), 0x00, 0xFF.toByte())

        assertNull(SharedImport.choose(binary, ConfigImport::decodeText, allowBinary = false))
    }

    @Test
    fun `only enc names are treated as encrypted configs`() {
        assertTrue(ConfigImport.looksLikeEncryptedConfig("client.json.enc"))
        assertTrue(ConfigImport.looksLikeEncryptedConfig("CLIENT.ENC"))
        assertFalse(ConfigImport.looksLikeEncryptedConfig("photo.png"))
        assertFalse(ConfigImport.looksLikeEncryptedConfig(null))
    }

    @Test
    fun `text payload goes through the decoder`() {
        val decoded = byteArrayOf(1, 2, 3)

        assertArrayEquals(
            decoded,
            SharedImport.choose(
                "flowdav://import?data=x".toByteArray(),
                { decoded },
                allowBinary = false
            )
        )
    }

    @Test
    fun `unrelated text is rejected instead of imported raw`() {
        assertNull(
            SharedImport.choose("just a note".toByteArray(), ConfigImport::decodeText, false)
        )
    }

    @Test
    fun `shared text link is decoded end to end`() {
        val payload = byteArrayOf(0x01, 0x02, 0x03)
        val link = "flowdav://import?data=" +
            Base64.getUrlEncoder().withoutPadding().encodeToString(payload)

        assertArrayEquals(
            payload,
            SharedImport.choose(link.toByteArray(), ConfigImport::decodeText, allowBinary = false)
        )
    }
}
