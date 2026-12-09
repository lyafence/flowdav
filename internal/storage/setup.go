package storage

import (
	"context"
	"errors"
	"fmt"

	"github.com/lyafence/flowdav/internal/config"
	"github.com/lyafence/flowdav/internal/logger"
)

func NewBackendFromConfig(ctx context.Context, cfg *config.WebDAVConfig, tlsFingerprint string) (Backend, *MultiBackend, error) {
	if cfg == nil {
		return nil, nil, errors.New("webdav config is nil")
	}

	if len(cfg.Backends) > 0 {
		backends := make([]Backend, len(cfg.Backends))
		for i, be := range cfg.Backends {
			var err error
			backends[i], err = NewWebDAVBackend(ctx, be.Login, be.Token, be.BasePath, be.URL, tlsFingerprint)
			if err != nil {
				return nil, nil, fmt.Errorf("backend[%d]: %w", i, err)
			}
		}
		multi := NewMultiBackend(backends)
		logger.Info("Using MultiBackend with %d providers", multi.NumBackends())
		return multi, multi, nil
	}

	be, err := NewWebDAVBackend(ctx, cfg.Login, cfg.Token, cfg.BasePath, cfg.URL, tlsFingerprint)
	if err != nil {
		return nil, nil, err
	}
	return be, nil, nil
}
