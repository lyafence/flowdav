package com.flowdav.app

import org.junit.Assert.assertEquals
import org.junit.Assert.assertNull
import org.junit.Test

class StartFailureKindTest {

    @Test
    fun `missing codes mean a clean stop`() {
        assertNull(startFailureKind(null, null))
        assertNull(startFailureKind("", ""))
    }

    @Test
    fun `deferred code is used`() {
        assertEquals(ProxyState.ErrorKind.RUNTIME, startFailureKind(null, "runtime"))
    }

    @Test
    fun `explicit status code wins over deferred`() {
        assertEquals(
            ProxyState.ErrorKind.STORAGE_INIT,
            startFailureKind("storage_init", "runtime")
        )
    }
}
