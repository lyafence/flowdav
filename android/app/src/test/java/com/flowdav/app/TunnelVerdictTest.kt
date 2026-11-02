package com.flowdav.app

import org.junit.Assert.assertEquals
import org.junit.Assert.assertNull
import org.junit.Test

/**
 * Pure mapping checks for the tunnel verdict. No Android runtime needed: the
 * function only picks resource ids, so a wrong branch is caught here instead of
 * on a device.
 */
class TunnelVerdictTest {

    @Test
    fun `connected verdict carries exit ip`() {
        val v = TunnelVerdict.of(ConnectionTest.Kind.OK_EXIT, detail = null, ip = "203.0.113.7")
        assertEquals(R.string.ct_state_connected, v.title)
        assertEquals(R.string.ct_exit_ip_fmt, v.detail)
        assertEquals("203.0.113.7", v.arg)
    }

    @Test
    fun `storage verdict maps known detail codes`() {
        assertEquals(
            R.string.ct_storage_auth,
            TunnelVerdict.of(ConnectionTest.Kind.STORAGE, "storage_auth", null).detail
        )
        assertEquals(
            R.string.ct_storage_unreachable,
            TunnelVerdict.of(ConnectionTest.Kind.STORAGE, "storage_unreachable", null).detail
        )
        assertEquals(
            R.string.ct_storage_not_running,
            TunnelVerdict.of(ConnectionTest.Kind.STORAGE, "not_running", null).detail
        )
    }

    @Test
    fun `unknown storage detail falls back to raw code`() {
        val v = TunnelVerdict.of(ConnectionTest.Kind.STORAGE, "weird_failure", null)
        assertEquals(R.string.ct_state_storage_error, v.title)
        assertEquals(R.string.ct_storage_error_fmt, v.detail)
        assertEquals("weird_failure", v.arg)
    }

    @Test
    fun `proxy not running has no format argument`() {
        val v = TunnelVerdict.of(ConnectionTest.Kind.PROXY_NOT_RUNNING, null, null)
        assertEquals(R.string.ct_state_not_running, v.title)
        assertEquals(R.string.ct_detail_not_running, v.detail)
        assertNull(v.arg)
    }

    @Test
    fun `warming and silent server verdicts stay informational`() {
        assertEquals(
            R.string.ct_state_ready,
            TunnelVerdict.of(ConnectionTest.Kind.OK_SERVER_TIMEOUT, null, null).title
        )
        assertEquals(
            R.string.ct_detail_warming,
            TunnelVerdict.of(ConnectionTest.Kind.OK_SERVER_TIMEOUT, null, null).detail
        )
        assertEquals(
            R.string.ct_detail_silent,
            TunnelVerdict.of(ConnectionTest.Kind.OK_SERVER_SILENT, null, null).detail
        )
        assertEquals(
            R.string.ct_detail_server_error,
            TunnelVerdict.of(ConnectionTest.Kind.OK_SERVER_ERROR, null, null).detail
        )
    }
}
