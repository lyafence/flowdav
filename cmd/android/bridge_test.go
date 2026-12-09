package flowdavmobile

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/lyafence/flowdav/internal/config"
)

func TestDecodeKey(t *testing.T) {
	validKey := base64.StdEncoding.EncodeToString(make([]byte, 32))
	shortKey := base64.StdEncoding.EncodeToString(make([]byte, 16))

	tests := []struct {
		name    string
		keyB64  string
		keyName string
		wantErr string
		wantLen int
	}{
		{"valid", validKey, "enc_key", "", 32},
		{"empty", "", "enc_key", "enc_key is required", 0},
		{"bad base64", "!!!", "enc_key", "invalid enc_key:", 0},
		{"wrong length", shortKey, "hmac_key", "hmac_key must be 32 bytes, got 16", 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := decodeKey(tt.keyB64, tt.keyName)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Len(t, got, tt.wantLen)
		})
	}
}

func TestParseConfigJSON(t *testing.T) {
	encKey := base64.StdEncoding.EncodeToString([]byte("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"))
	hmacKey := base64.StdEncoding.EncodeToString([]byte("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"))
	makeCfg := func(encKey, hmacKey string) []byte {
		return []byte(`{"enc_key":"` + encKey + `","hmac_key":"` + hmacKey + `","webdav":{"url":"http://example.com"}}`)
	}

	tests := []struct {
		name    string
		data    []byte
		wantErr string
	}{
		{"valid", makeCfg(encKey, hmacKey), ""},
		{"missing webdav", []byte(`{"enc_key":"` + encKey + `","hmac_key":"` + hmacKey + `"}`), "webdav config is required"},
		{"missing enc_key", []byte(`{"hmac_key":"` + hmacKey + `","webdav":{"url":"http://example.com"}}`), "enc_key is required"},
		{"missing hmac_key", []byte(`{"enc_key":"` + encKey + `","webdav":{"url":"http://example.com"}}`), "hmac_key is required"},
		{"invalid JSON", []byte(`{bad`), "invalid character"},
		{"bad enc_key", makeCfg("!!!", hmacKey), "invalid enc_key:"},
		{"bad hmac_key", makeCfg(encKey, "!!!"), "invalid hmac_key:"},
		{"short key", makeCfg(base64.StdEncoding.EncodeToString(make([]byte, 16)), hmacKey), "invalid enc_key: must be 32 bytes"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := parseConfigJSON(tt.data)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				require.Nil(t, cfg)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, cfg)
			require.NotNil(t, cfg.WebDAV)
			require.Len(t, cfg.EncKeyDecoded, 32)
			require.Len(t, cfg.HMacKeyDecoded, 32)
		})
	}
}

func TestParseConfigJSONDefaults(t *testing.T) {
	encKey := base64.StdEncoding.EncodeToString([]byte("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"))
	hmacKey := base64.StdEncoding.EncodeToString([]byte("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"))
	cfg, err := parseConfigJSON([]byte(`{"enc_key":"` + encKey + `","hmac_key":"` + hmacKey + `","webdav":{"url":"http://example.com"},"max_message_size":65536,"log_level":"debug"}`))
	require.NoError(t, err)
	require.Equal(t, 65536, cfg.MaxMessageSize)
	require.Equal(t, "debug", cfg.LogLevel)
}

func TestIsEncryptedConfig(t *testing.T) {
	require.False(t, IsEncryptedConfig([]byte(`{"webdav":{}}`)), "plain JSON reported as encrypted")
	require.True(t, IsEncryptedConfig([]byte{0xff, 0xfe, 0x00}), "invalid UTF-8 not reported as encrypted")
}

// TestErrorCodesStable pins the wire values of the bridge ErrorCode constants.
// These strings are the contract consumed by Android's ProxyState.ErrorKind
// (android/app/src/main/java/com/flowdav/app/ProxyState.kt); changing a value
// here without updating the Kotlin side silently breaks UI error mapping.
func TestErrorCodesStable(t *testing.T) {
	want := []string{
		"encrypted_no_password",
		"decrypt_failed",
		"invalid_config",
		"invalid_key",
		"already_running",
		"stopped",
		"storage_init",
		"listen_failed",
		"runtime",
		"unknown",
	}
	got := []string{
		string(ErrEncryptedNoPw),
		string(ErrDecryptFailed),
		string(ErrInvalidConfig),
		string(ErrInvalidKey),
		string(ErrAlreadyRunning),
		string(ErrStopped),
		string(ErrStorageInit),
		string(ErrListenFailed),
		string(ErrRuntime),
		string(ErrUnknown),
	}
	require.Equal(t, want, got, "keep ProxyState.ErrorKind in sync")
}

// TestStorageTestCodesStable pins the storage self-test wire values; the
// Kotlin side consumes them by literal. Renaming breaks the UI mapping.
func TestStorageTestCodesStable(t *testing.T) {
	want := []string{
		"ok",
		"not_running",
		"storage_unreachable",
		"storage_auth",
	}
	got := []string{
		storageTestOK,
		storageTestNotRun,
		storageTestUnreach,
		storageTestAuth,
	}
	require.Equal(t, want, got)
}

func TestRedactURL(t *testing.T) {
	require.Equal(t, "https://redacted@dav.example.com/x", redactURL("https://user:tok3n@dav.example.com/x"))
	require.Equal(t, "https://dav.example.com/x", redactURL("https://dav.example.com/x"))
	require.Equal(t, "://bad", redactURL("://bad"))
}

// TestGetLogsKeepsNewestLines is a regression test: when the log exceeds the
// UI budget, the OLDEST lines must be dropped — the newest ones are what the
// user needs to diagnose a failure.
func TestGetLogsKeepsNewestLines(t *testing.T) {
	resetLogs := func() {
		logMu.Lock()
		logBuf = [50]string{}
		logHead, logCount = 0, 0
		logMu.Unlock()
	}
	resetLogs()
	t.Cleanup(resetLogs)

	for i := 0; i < 50; i++ {
		logEvent("line-%02d %s", i, strings.Repeat("x", 40))
	}
	logs := getLogs()
	require.Contains(t, logs, "line-49", "newest log line must be present")
	require.NotContains(t, logs, "line-00", "oldest log line must be dropped")
	require.LessOrEqual(t, len(logs), maxLogBytes+8)
}

// TestSetSocks5AuthRejectsPartialPair verifies a partial credential pair is
// never stored: it would otherwise silently select NoAuth (fail-open) at the
// next start, and stale credentials must not leak into unrelated starts.
func TestSetSocks5AuthRejectsPartialPair(t *testing.T) {
	clear := func() {
		mu.Lock()
		pendingSocks5User, pendingSocks5Pass = "", ""
		mu.Unlock()
	}
	clear()
	t.Cleanup(clear)

	SetSocks5Auth("user", "")
	mu.Lock()
	u, p := pendingSocks5User, pendingSocks5Pass
	mu.Unlock()
	require.Empty(t, u, "partial pair must not be stored")
	require.Empty(t, p)

	SetSocks5Auth("user", "pass")
	mu.Lock()
	u, p = pendingSocks5User, pendingSocks5Pass
	mu.Unlock()
	require.Equal(t, "user", u)
	require.Equal(t, "pass", p)
}

// TestStartStopStateMachine covers the start-in-progress flags: the bridge
// releases its lock during the WebDAV login, so a Stop (or the UI poll loop)
// can arrive while `starting` is true and must not race the startup.
func TestStartStopStateMachine(t *testing.T) {
	reset := func() {
		mu.Lock()
		starting, stopRequested = false, false
		eng, cancel = nil, nil
		mu.Unlock()
	}
	reset()
	t.Cleanup(reset)

	// A second start while one is in progress is refused, and observers can
	// tell "starting" from "stopped" (the watchdog relies on it).
	mu.Lock()
	starting = true
	mu.Unlock()
	st := GetStatus()
	require.True(t, st.Starting, "GetStatus must report a start in progress")
	require.False(t, st.Running)
	err := startProxy(&config.AppConfig{}, "127.0.0.1:0")
	require.Equal(t, ErrAlreadyRunning, codeOf(err))

	// Stop during the start is deferred, not applied to a half-built engine.
	StopProxy()
	mu.Lock()
	deferred := stopRequested
	mu.Unlock()
	require.True(t, deferred, "Stop during start must be deferred")

	// The deferred error path returns immediately instead of blocking.
	mu.Lock()
	stopRequested = false
	mu.Unlock()
	require.Empty(t, StopAndError())
	mu.Lock()
	deferred = stopRequested
	mu.Unlock()
	require.True(t, deferred, "StopAndError during start must also defer")
}

// TestStartFailureExposesErrorCode: a failed start must leave its code in
// GetStatus so a second caller (or the status poll) sees the real reason.
func TestStartFailureExposesErrorCode(t *testing.T) {
	reset := func() {
		mu.Lock()
		starting, stopRequested = false, false
		startCancel = nil
		eng, cancel = nil, nil
		lastErrCode = ""
		mu.Unlock()
	}
	reset()
	t.Cleanup(reset)

	err := startProxy(&config.AppConfig{WebDAV: &config.WebDAVConfig{}}, "127.0.0.1:0")
	require.Equal(t, ErrInvalidConfig, codeOf(err))
	require.Equal(t, string(ErrInvalidConfig), GetStatus().ErrorCode)
}

// TestStopProxyCancelsStartupLogin: a stop while the WebDAV login is in flight
// must abort the login instead of leaving the bridge "starting" until the HTTP
// client times out.
func TestStopProxyCancelsStartupLogin(t *testing.T) {
	reset := func() {
		mu.Lock()
		starting, stopRequested = false, false
		startCancel = nil
		eng, cancel = nil, nil
		mu.Unlock()
	}
	reset()
	t.Cleanup(reset)

	blocked := make(chan struct{}, 1)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		select {
		case blocked <- struct{}{}:
		default:
		}
		<-release
	}))
	defer srv.Close()
	defer close(release)

	cfg := &config.AppConfig{
		WebDAV:  &config.WebDAVConfig{URL: srv.URL, Login: "user", Token: "token"},
		EncKey:  base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32)),
		HMacKey: base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{2}, 32)),
	}

	done := make(chan error, 1)
	go func() { done <- startProxy(cfg, "127.0.0.1:0") }()

	select {
	case <-blocked:
	case <-time.After(5 * time.Second):
		t.Fatal("startup never reached the WebDAV server")
	}

	StopProxy()

	select {
	case err := <-done:
		require.Equal(t, ErrStopped, codeOf(err))
	case <-time.After(3 * time.Second):
		t.Fatal("startProxy blocked after StopProxy")
	}
}

func TestCodeOfClassifies(t *testing.T) {
	require.Equal(t, ErrStorageInit, codeOf(coded(ErrStorageInit, errors.New("boom"))))
	require.Equal(t, ErrListenFailed, codeOf(fmt.Errorf("listen: %w", coded(ErrListenFailed, errors.New("boom")))))
	require.Equal(t, ErrUnknown, codeOf(errors.New("plain error")))
}
