package storage

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/lyafence/flowdav/internal/config"
)

// TestNewBackendFromConfigHonorsCanceledContext: startup performs a WebDAV
// login, so a canceled context (StopProxy during start, CLI shutdown) must
// abort it instead of blocking until the HTTP client times out.
func TestNewBackendFromConfigHonorsCanceledContext(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusMethodNotAllowed)
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	cfg := &config.WebDAVConfig{URL: srv.URL, Login: "user", Token: "token"}
	_, _, err := NewBackendFromConfig(ctx, cfg, "")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want context.Canceled", err)
	}
}
