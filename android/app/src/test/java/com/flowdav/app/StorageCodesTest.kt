package com.flowdav.app

import java.io.File
import org.junit.Assert.assertNotEquals
import org.junit.Assert.assertTrue
import org.junit.Test

/**
 * Reads the storage self-test codes from cmd/android/bridge.go and asserts each
 * maps to a specific verdict, not the generic fallback.
 */
class StorageCodesTest {

    private val codeConstRegex = Regex("""storageTest\w+\s*=\s*"([^"]+)"""")

    private fun bridgeGoFile(): File {
        var dir = File(".").absoluteFile
        repeat(6) {
            val candidate = File(dir, "cmd/android/bridge.go")
            if (candidate.isFile) return candidate
            dir = dir.parentFile
                ?: throw AssertionError("cmd/android/bridge.go not found from ${File(".").absolutePath}")
        }
        throw AssertionError("cmd/android/bridge.go not found from ${File(".").absolutePath}")
    }

    @Test
    fun everyStorageTestCodeIsHandled() {
        val codes = codeConstRegex.findAll(bridgeGoFile().readText())
            .map { it.groupValues[1] }
            .filter { it != "ok" } // success carries no mapped failure code
            .toList()

        assertTrue("no storage test codes parsed from bridge.go", codes.isNotEmpty())

        val fallback = R.string.ct_storage_error_fmt
        codes.forEach { code ->
            val detail = TunnelVerdict.of(ConnectionTest.Kind.STORAGE, code, null).detail
            assertNotEquals(
                "storage test code '$code' falls back to the generic storage error",
                fallback,
                detail
            )
        }
    }
}
