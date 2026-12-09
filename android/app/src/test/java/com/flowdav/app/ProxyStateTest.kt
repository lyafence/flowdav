package com.flowdav.app

import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

class ProxyStateTest {

    @Test
    fun `running is active`() {
        assertTrue(isProxyActive(running = true, starting = false))
    }

    @Test
    fun `starting is active`() {
        assertTrue(isProxyActive(running = false, starting = true))
    }

    @Test
    fun `stopped is not active`() {
        assertFalse(isProxyActive(running = false, starting = false))
    }
}
