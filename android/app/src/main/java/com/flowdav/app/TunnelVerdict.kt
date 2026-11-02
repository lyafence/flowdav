package com.flowdav.app

/**
 * Pure mapping from a [ConnectionTest] outcome to string resources.
 *
 * Kept free of Context so the mapping is unit-testable without an emulator;
 * the UI layer formats the resources and appends the verdict age.
 */
object TunnelVerdict {

    /**
     * @property title headline resource ("Connected", "Storage error", …)
     * @property detail optional supporting resource
     * @property arg single format argument for [detail], if any
     */
    data class Text(val title: Int, val detail: Int? = null, val arg: String? = null)

    fun of(kind: ConnectionTest.Kind, detail: String?, ip: String?): Text = when (kind) {
        ConnectionTest.Kind.PROXY_NOT_RUNNING ->
            Text(R.string.ct_state_not_running, R.string.ct_detail_not_running)

        ConnectionTest.Kind.STORAGE -> Text(
            R.string.ct_state_storage_error,
            when (detail) {
                "not_running" -> R.string.ct_storage_not_running
                "storage_auth" -> R.string.ct_storage_auth
                "storage_unreachable" -> R.string.ct_storage_unreachable
                else -> R.string.ct_storage_error_fmt
            },
            detail
        )

        ConnectionTest.Kind.OK_EXIT ->
            Text(R.string.ct_state_connected, R.string.ct_exit_ip_fmt, ip)

        ConnectionTest.Kind.OK_SERVER_TIMEOUT ->
            Text(R.string.ct_state_ready, R.string.ct_detail_warming)

        ConnectionTest.Kind.OK_SERVER_SILENT ->
            Text(R.string.ct_state_ready, R.string.ct_detail_silent)

        ConnectionTest.Kind.OK_SERVER_ERROR ->
            Text(R.string.ct_state_ready, R.string.ct_detail_server_error)
    }
}
