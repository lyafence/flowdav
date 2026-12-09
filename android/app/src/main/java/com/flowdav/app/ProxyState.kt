package com.flowdav.app

data class ProxyState(
    val running: Boolean = false,
    val sessions: Long = 0L,
    val listenAddr: String = "",
    val logs: String = "",
    val error: ErrorKind = ErrorKind.NONE,
    val status: Status = Status.STOPPED,
    val startedAt: Long = 0L,
    val passwordSaved: Boolean = false,
    val tunnel: TunnelCheck? = null,
    val tunnelChecking: Boolean = false
) {
    enum class Status { STOPPED, CONNECTING, RUNNING, ERROR }

    /** Stable failure codes; bridge-sourced values mirror ErrorCode in cmd/android/bridge.go. */
    enum class ErrorKind(val code: String) {
        NONE(""),
        ENCRYPTED_NO_PASSWORD("encrypted_no_password"),
        DECRYPT_FAILED("decrypt_failed"),
        INVALID_CONFIG("invalid_config"),
        INVALID_KEY("invalid_key"),
        ALREADY_RUNNING("already_running"),
        STOPPED("stopped"),
        STORAGE_INIT("storage_init"),
        LISTEN_FAILED("listen_failed"),
        RUNTIME("runtime"),
        UNKNOWN("unknown"),
        MANUAL_FIELDS("manual_fields"),
        FILE_REQUIRED("file_required"),
        CONFIG_OPEN("config_open"),
        FAILED_START("failed_start");

        companion object {
            fun fromCode(code: String?): ErrorKind = entries.firstOrNull { it.code == code } ?: UNKNOWN
        }
    }
}

/** A start in progress is active: stopping it would cancel a legitimate boot/tile start. */
internal fun isProxyActive(running: Boolean, starting: Boolean): Boolean = running || starting

/** Error kind for a start that returned success but is not running; null means a clean stop. */
internal fun startFailureKind(errorCode: String?, deferredCode: String?): ProxyState.ErrorKind? {
    val code = errorCode?.ifEmpty { null } ?: deferredCode?.ifEmpty { null } ?: return null
    return ProxyState.ErrorKind.fromCode(code)
}

/** Last tunnel self-test verdict; owned by ProxyManager so it survives recreation. */
data class TunnelCheck(val ok: Boolean, val kind: ConnectionTest.Kind, val ip: String?, val detail: String?, val testedAt: Long)
