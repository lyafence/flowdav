package com.flowdav.app

import android.content.Context
import android.net.ConnectivityManager
import android.net.Network
import android.net.Uri
import android.util.Log
import androidx.core.content.edit
import androidx.core.net.toUri
import androidx.lifecycle.ViewModel
import androidx.lifecycle.ViewModelProvider
import androidx.lifecycle.viewModelScope
import com.flowdav.app.flowdavmobile.Flowdavmobile
import java.util.TimeZone
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.NonCancellable
import kotlinx.coroutines.currentCoroutineContext
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.isActive
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext

class ProxyManager(private val appContext: Context, private val configReader: ContentResolverConfigReader) : ViewModel() {

    private val _state = MutableStateFlow(ProxyState())
    val state: StateFlow<ProxyState> = _state.asStateFlow()

    private var startJob: Job? = null
    private var reconnectAttempts = 0
    private var testJob: Job? = null
    private var lastProbe: ProbeParams? = null
    private var networkCallback: ConnectivityManager.NetworkCallback? = null

    init {
        registerNetworkWatch()
    }

    // In-memory only: a Bundle survives process death and is not encrypted.
    private var manualDraft: ManualFields? = null

    data class ManualFields(val url: String, val login: String, val token: String, val encKey: String, val hmacKey: String)

    private data class ProbeParams(val host: String, val port: Int, val user: String?, val pass: String?)

    fun saveDraft(fields: ManualFields?) {
        manualDraft = fields
    }

    fun loadDraft(): ManualFields? = manualDraft

    fun start(
        listenAddr: String,
        socks5User: String?,
        socks5Pass: String?,
        fileUri: Uri?,
        password: String,
        isManualMode: Boolean,
        manualFields: ManualFields?
    ) {
        if (isManualMode && manualFields == null) {
            _state.value = ProxyState(
                status = ProxyState.Status.ERROR,
                error = ProxyState.ErrorKind.MANUAL_FIELDS
            )
            return
        }
        if (!isManualMode && fileUri == null) {
            _state.value = ProxyState(
                status = ProxyState.Status.ERROR,
                error = ProxyState.ErrorKind.FILE_REQUIRED
            )
            return
        }

        startJob?.cancel()
        // A new start invalidates the previous tunnel verdict and probe
        // parameters; keeping them would present stale state as current.
        testJob?.cancel()
        testJob = null
        lastProbe = null
        startJob = viewModelScope.launch {
            if (!isActive) return@launch
            _state.value = _state.value.copy(
                status = ProxyState.Status.CONNECTING,
                running = false,
                sessions = 0,
                logs = "",
                error = ProxyState.ErrorKind.NONE,
                tunnel = null,
                tunnelChecking = false
            )

            // A start that raced another (tile/boot/watchdog) is not an error:
            // the winner publishes the engine and the poll loop promotes it.
            var alreadyStarting = false
            var stoppedDuringStart = false
            val errorKind: ProxyState.ErrorKind = try {
                withContext(Dispatchers.IO) {
                    try {
                        // Go has no system timezone on Android; tell the log
                        // buffer the device offset so Diagnostics matches the
                        // phone clock instead of showing UTC.
                        Flowdavmobile.setTimezoneOffset(
                            (TimeZone.getDefault().getOffset(System.currentTimeMillis()) / 60_000).toLong()
                        )
                        if (socks5User != null && socks5Pass != null) {
                            Flowdavmobile.setSocks5Auth(socks5User, socks5Pass)
                        }
                        val result = if (isManualMode && manualFields != null) {
                            Flowdavmobile.startProxyManual(
                                manualFields.url,
                                manualFields.login,
                                manualFields.token,
                                manualFields.encKey,
                                manualFields.hmacKey,
                                listenAddr
                            )
                        } else {
                            val read = configReader.read(fileUri!!)
                            if (read.isFailure) {
                                Log.w(TAG, "config read failed", read.exceptionOrNull())
                                return@withContext ProxyState.ErrorKind.CONFIG_OPEN
                            }
                            Flowdavmobile.startProxyFromData(read.getOrThrow(), password, listenAddr)
                        }
                        if (result.success) {
                            ProxyState.ErrorKind.NONE
                        } else if (result.code == ProxyState.ErrorKind.ALREADY_RUNNING.code) {
                            // Either the engine is already up or another start
                            // is still logging in; both are handled by the
                            // status poll, not by showing a failure.
                            alreadyStarting = Flowdavmobile.getStatus()?.running != true
                            ProxyState.ErrorKind.NONE
                        } else if (result.code == ProxyState.ErrorKind.STOPPED.code) {
                            // Stop arrived during login: a normal stop, not a
                            // failed start.
                            stoppedDuringStart = true
                            ProxyState.ErrorKind.NONE
                        } else {
                            ProxyState.ErrorKind.fromCode(result.code)
                        }
                    } catch (e: Exception) {
                        Log.w(TAG, "startProxy failed", e)
                        ProxyState.ErrorKind.UNKNOWN
                    }
                }
            } catch (e: CancellationException) {
                // Blocking gomobile start: if it completed after cancellation,
                // kill the orphan off the main thread.
                withContext(NonCancellable + Dispatchers.IO) {
                    Flowdavmobile.stopProxy()
                }
                throw e
            }

            if (stoppedDuringStart) {
                _state.value = ProxyState(
                    status = ProxyState.Status.STOPPED,
                    running = false
                )
                return@launch
            }

            if (alreadyStarting) {
                _state.value = _state.value.copy(
                    status = ProxyState.Status.CONNECTING,
                    error = ProxyState.ErrorKind.NONE
                )
                return@launch
            }

            if (!isActive) {
                if (errorKind == ProxyState.ErrorKind.NONE) {
                    withContext(NonCancellable + Dispatchers.IO) { Flowdavmobile.stopProxy() }
                }
                return@launch
            }

            if (errorKind != ProxyState.ErrorKind.NONE) {
                _state.value = ProxyState(
                    status = ProxyState.Status.ERROR,
                    error = errorKind
                )
                return@launch
            }

            // Give SOCKS5 server a moment to start, then check.
            delay(200)

            if (!isActive) return@launch

            val status = withContext(Dispatchers.IO) { Flowdavmobile.getStatus() }
            if (status?.running == true) {
                // Persist the password only after a confirmed start; a failed
                // attempt must never overwrite a previously valid secret.
                val passwordSaved = if (!isManualMode && fileUri != null && password.isNotEmpty()) {
                    try {
                        withContext(Dispatchers.IO) {
                            PrefsStore.get(appContext).edit(commit = true) {
                                putString(PrefsStore.PREF_PASSWORD, password)
                                putString(PrefsStore.PREF_PASSWORD_CONFIG, fileUri.toString())
                            }
                        }
                        true
                    } catch (e: CancellationException) {
                        throw e
                    } catch (e: Exception) {
                        Log.w(TAG, "master password save failed", e)
                        false
                    }
                } else {
                    false
                }
                rememberLastRun(
                    status.listenAddr.ifBlank { listenAddr },
                    socks5User,
                    socks5Pass,
                    fileUri,
                    isManualMode,
                    manualFields
                )
                _state.value = ProxyState(
                    running = true,
                    status = ProxyState.Status.RUNNING,
                    listenAddr = status.listenAddr.ifBlank { listenAddr },
                    logs = status.logs.orEmpty(),
                    startedAt = System.currentTimeMillis(),
                    passwordSaved = passwordSaved
                )
            } else {
                // Phase 2: deferred error (see bridge.go StopAndError doc).
                // No code means a stop raced the start, not a failure.
                val deferredCode = withContext(Dispatchers.IO) { Flowdavmobile.stopAndError() }
                val kind = startFailureKind(status?.errorCode, deferredCode)
                _state.value = if (kind == null) {
                    ProxyState(status = ProxyState.Status.STOPPED, running = false)
                } else {
                    ProxyState(status = ProxyState.Status.ERROR, error = kind)
                }
            }
        }
    }

    fun stop() {
        startJob?.cancel()
        startJob = null
        testJob?.cancel()
        testJob = null
        // Engine shutdown drains queued uploads (bounded) — keep it off the
        // main thread so the UI never blocks on JNI.
        viewModelScope.launch(Dispatchers.IO) { Flowdavmobile.stopProxy() }
        _state.value = _state.value.copy(
            running = false,
            status = ProxyState.Status.STOPPED,
            sessions = 0,
            error = ProxyState.ErrorKind.NONE,
            tunnel = null,
            tunnelChecking = false
        )
    }

    fun startFromSaved() {
        val last = LastRunStore.load(appContext) ?: return
        start(
            listenAddr = last.startListenAddr(),
            socks5User = last.socks5User,
            socks5Pass = last.socks5Pass,
            fileUri = last.fileUri?.toUri(),
            password = LastRunStore.resolvePassword(appContext, last.fileUri),
            isManualMode = last.manual,
            manualFields = if (last.manual) {
                ManualFields(
                    last.manualUrl ?: "",
                    last.manualLogin ?: "",
                    last.manualToken ?: "",
                    last.manualEncKey ?: "",
                    last.manualHmacKey ?: ""
                )
            } else {
                null
            }
        )
    }

    /**
     * Restores UI state when the activity is (re)created while the engine is
     * still running. Called from onResume; without it the screen shows
     * "Stopped" even though the proxy is alive. The start timestamp and the
     * tunnel verdict live in this ViewModel, so they survive a rotation.
     */
    fun reconcile() {
        viewModelScope.launch {
            val s = withContext(Dispatchers.IO) { Flowdavmobile.getStatus() } ?: return@launch
            val cur = _state.value
            if (!s.running) {
                if (s.starting && cur.status != ProxyState.Status.CONNECTING) {
                    _state.value = cur.copy(
                        running = false,
                        status = ProxyState.Status.CONNECTING,
                        error = ProxyState.ErrorKind.NONE
                    )
                }
                return@launch
            }
            if (cur.status == ProxyState.Status.RUNNING) return@launch
            _state.value = cur.copy(
                running = true,
                status = ProxyState.Status.RUNNING,
                listenAddr = s.listenAddr.ifBlank { cur.listenAddr },
                logs = s.logs.orEmpty(),
                sessions = s.activeSessions,
                error = ProxyState.ErrorKind.NONE,
                startedAt = cur.startedAt.takeIf { it > 0L } ?: System.currentTimeMillis()
            )
        }
    }

    /**
     * Runs the tunnel self-test. Owned by the ViewModel so a rotation or a trip
     * to the background neither cancels the probe nor forgets its verdict.
     */
    fun runConnectionTest(host: String, port: Int, user: String?, pass: String?) {
        if (_state.value.status != ProxyState.Status.RUNNING) return
        lastProbe = ProbeParams(host, port, user, pass)
        testJob?.cancel()
        _state.value = _state.value.copy(tunnelChecking = true)
        testJob = viewModelScope.launch {
            // A thrown probe must still clear the in-progress flag, otherwise
            // the spinner would spin forever with no verdict.
            val result = try {
                withContext(Dispatchers.IO) { ConnectionTest.probe(host, port, user, pass) }
            } catch (e: CancellationException) {
                throw e
            } catch (e: Exception) {
                Log.w(TAG, "connection probe failed", e)
                null
            }
            _state.value = _state.value.copy(
                tunnelChecking = false,
                tunnel = result?.let {
                    TunnelCheck(
                        ok = it.ok,
                        kind = it.kind,
                        ip = it.ip,
                        detail = it.detail,
                        testedAt = System.currentTimeMillis()
                    )
                }
            )
        }
    }

    /** Re-probes when the verdict aged out (called on resume). */
    fun retestIfStale() = retest(force = false)

    private fun retest(force: Boolean) {
        viewModelScope.launch {
            val params = lastProbe ?: return@launch
            val st = _state.value
            if (st.status != ProxyState.Status.RUNNING || st.tunnelChecking) return@launch
            val age = st.tunnel?.let { System.currentTimeMillis() - it.testedAt } ?: Long.MAX_VALUE
            val minAge = if (force) NETWORK_RETEST_DEBOUNCE_MS else TUNNEL_TTL_MS
            if (age < minAge) return@launch
            runConnectionTest(params.host, params.port, params.user, params.pass)
        }
    }

    /**
     * Any connectivity change invalidates the verdict — a fresh result from
     * the previous network proves nothing. Re-probe on a new network, drop the
     * verdict when one goes away.
     */
    private fun registerNetworkWatch() {
        val cm = appContext.getSystemService(Context.CONNECTIVITY_SERVICE) as? ConnectivityManager ?: return
        val callback = object : ConnectivityManager.NetworkCallback() {
            override fun onAvailable(network: Network) = retest(force = true)

            override fun onLost(network: Network) {
                // A verdict from the previous network proves nothing.
                viewModelScope.launch {
                    if (_state.value.tunnel != null) {
                        _state.value = _state.value.copy(tunnel = null)
                    }
                }
            }
        }
        runCatching {
            cm.registerDefaultNetworkCallback(callback)
            networkCallback = callback
        }.onFailure { Log.w(TAG, "network watch unavailable", it) }
    }

    override fun onCleared() {
        networkCallback?.let { callback ->
            runCatching {
                (appContext.getSystemService(Context.CONNECTIVITY_SERVICE) as? ConnectivityManager)
                    ?.unregisterNetworkCallback(callback)
            }
            networkCallback = null
        }
        testJob?.cancel()
        testJob = null
    }

    /**
     * Polls bridge status while the UI is visible. Driven by
     * repeatOnLifecycle(STARTED) from the activity, so it stops in the
     * background — the foreground service keeps the proxy alive on its own,
     * and background polling would only waste battery.
     *
     * RUNTIME deaths (SOCKS5 goroutine died) are auto-retried with backoff up
     * to [MAX_AUTO_RECONNECTS]; the service watchdog covers the background.
     */
    suspend fun pollLoop() {
        var reportedDead = false
        var stableTicks = 0
        while (currentCoroutineContext().isActive) {
            delay(1000)
            val s = withContext(Dispatchers.IO) { Flowdavmobile.getStatus() } ?: continue
            if (!s.running) {
                // A start in progress is alive, not dead: killing it here
                // cancelled legitimate starts and broke auto-reconnect.
                if (s.starting == true) {
                    if (_state.value.status != ProxyState.Status.CONNECTING) {
                        _state.value = _state.value.copy(
                            running = false,
                            status = ProxyState.Status.CONNECTING,
                            error = ProxyState.ErrorKind.NONE
                        )
                    }
                    stableTicks = 0
                    continue
                }
                if (startJob?.isActive == true) {
                    stableTicks = 0
                    continue
                }
                stableTicks = 0
                if (reportedDead) continue
                reportedDead = true
                val deferredCode = withContext(Dispatchers.IO) { Flowdavmobile.stopAndError() }
                val code = s.errorCode?.ifEmpty { null } ?: deferredCode.ifEmpty { null }
                val kind = code?.let { ProxyState.ErrorKind.fromCode(it) } ?: ProxyState.ErrorKind.NONE
                // Don't clobber a specific error already on screen: a failed
                // auto-reconnect surfaces its own kind, and the next poll tick
                // would otherwise downgrade it to STOPPED/NONE before the user
                // can read it.
                if (_state.value.status != ProxyState.Status.ERROR) {
                    val cur = _state.value
                    testJob?.cancel()
                    testJob = null
                    _state.value = cur.copy(
                        running = false,
                        status = if (kind == ProxyState.ErrorKind.NONE) {
                            ProxyState.Status.STOPPED
                        } else {
                            ProxyState.Status.ERROR
                        },
                        sessions = 0,
                        error = kind,
                        logs = s.logs.orEmpty().ifBlank { cur.logs },
                        tunnel = null,
                        tunnelChecking = false
                    )
                }

                val autoReconnectable = kind == ProxyState.ErrorKind.RUNTIME &&
                    reconnectAttempts < MAX_AUTO_RECONNECTS &&
                    LastRunStore.load(appContext) != null
                if (autoReconnectable) {
                    reconnectAttempts++
                    delay(RECONNECT_DELAYS[reconnectAttempts - 1])
                    _state.value = _state.value.copy(
                        running = false,
                        status = ProxyState.Status.CONNECTING,
                        sessions = 0,
                        error = ProxyState.ErrorKind.NONE
                    )
                    reportedDead = false
                    startFromSaved()
                }
                continue
            }
            reportedDead = false
            stableTicks++
            if (stableTicks >= STABLE_TICKS_TO_RESET) reconnectAttempts = 0
            val code = s.errorCode?.ifEmpty { null }
            val cur = _state.value
            _state.value = if (cur.status != ProxyState.Status.RUNNING) {
                // Engine alive from a non-UI start: promote before UI
                // STOPPED/ERROR cleanup kills its foreground service.
                cur.copy(
                    running = true,
                    status = ProxyState.Status.RUNNING,
                    listenAddr = s.listenAddr.ifBlank { cur.listenAddr },
                    startedAt = cur.startedAt.takeIf { it > 0L } ?: System.currentTimeMillis(),
                    sessions = s.activeSessions,
                    logs = s.logs ?: "",
                    error = code?.let { ProxyState.ErrorKind.fromCode(it) } ?: ProxyState.ErrorKind.NONE
                )
            } else {
                cur.copy(
                    sessions = s.activeSessions,
                    logs = s.logs ?: "",
                    error = code?.let { ProxyState.ErrorKind.fromCode(it) } ?: ProxyState.ErrorKind.NONE
                )
            }
        }
    }

    private fun rememberLastRun(
        listenAddr: String,
        socks5User: String?,
        socks5Pass: String?,
        fileUri: Uri?,
        isManualMode: Boolean,
        manualFields: ManualFields?
    ) {
        LastRunStore.save(
            appContext,
            LastRun(
                manual = isManualMode,
                listenAddr = listenAddr,
                socks5User = socks5User,
                socks5Pass = socks5Pass,
                fileUri = fileUri?.toString(),
                manualUrl = manualFields?.url,
                manualLogin = manualFields?.login,
                manualToken = manualFields?.token,
                manualEncKey = manualFields?.encKey,
                manualHmacKey = manualFields?.hmacKey
            )
        )
    }

    companion object {
        private const val TAG = "ProxyManager"
        private const val MAX_AUTO_RECONNECTS = 3
        private const val STABLE_TICKS_TO_RESET = 60

        /** Verdict older than this is re-checked on resume. */
        private const val TUNNEL_TTL_MS = 10 * 60_000L

        /** Guard against a network handoff firing several callbacks in a row. */
        private const val NETWORK_RETEST_DEBOUNCE_MS = 5_000L
        private val RECONNECT_DELAYS = longArrayOf(2_000L, 5_000L, 15_000L)
    }
}

class ProxyManagerFactory(private val appContext: Context, private val configReader: ContentResolverConfigReader) :
    ViewModelProvider.Factory {
    @Suppress("UNCHECKED_CAST")
    override fun <T : ViewModel> create(modelClass: Class<T>): T = ProxyManager(appContext, configReader) as T
}
