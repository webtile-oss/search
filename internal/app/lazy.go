package app

import (
	"context"
	"errors"
	"log/slog"
	"sync"

	"github.com/webtile-oss/search/internal/brand"
	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/serr"
)

// attachFunc connects to the shared daemon and returns the service and its cleanup.
type attachFunc func(ctx context.Context) (engine.Service, func(), error)

// lazyService connects to the shared daemon on first use and again after a failed attempt. The stdio
// MCP server keeps running when the daemon cannot be reached, so the harness shows the real cause in
// the tool result instead of only "MCP connection closed".
type lazyService struct {
	attach attachFunc
	logger *slog.Logger

	mu      sync.Mutex
	svc     engine.Service
	cleanup func()
}

func newLazyService(attach attachFunc, logger *slog.Logger) *lazyService {
	return &lazyService{attach: attach, logger: logger}
}

// connect returns the attached service, attaching first when needed. A failure is returned as a
// DAEMON_UNAVAILABLE error whose message names the cause and the next step.
func (l *lazyService) connect(ctx context.Context) (engine.Service, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.svc != nil {
		return l.svc, nil
	}
	svc, cleanup, err := l.attach(ctx)
	if err != nil {
		l.logger.WarnContext(ctx, "cannot reach the shared daemon", "error", err)
		return nil, attachError(err)
	}
	l.svc, l.cleanup = svc, cleanup
	return svc, nil
}

// Close releases the attached service, if any.
func (l *lazyService) Close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.cleanup != nil {
		l.cleanup()
	}
	l.svc, l.cleanup = nil, nil
}

func attachError(err error) error {
	msg := err.Error()
	var se *serr.Error
	if errors.As(err, &se) && se.Message != "" {
		msg = se.Message
	}
	return serr.Wrap(serr.CodeDaemonUnavailable,
		"cannot reach the shared "+brand.BinaryName+" daemon: "+msg+
			` (run "`+brand.BinaryName+` doctor"; "`+brand.BinaryName+` daemon stop" stops a stuck daemon)`, err)
}

func (l *lazyService) Search(ctx context.Context, q engine.Query) (engine.SearchResult, error) {
	svc, err := l.connect(ctx)
	if err != nil {
		return engine.SearchResult{}, err
	}
	return svc.Search(ctx, q)
}

func (l *lazyService) SearchBatch(ctx context.Context, req engine.BatchRequest) (engine.BatchResult, error) {
	svc, err := l.connect(ctx)
	if err != nil {
		return engine.BatchResult{}, err
	}
	return svc.SearchBatch(ctx, req)
}

func (l *lazyService) Lookup(ctx context.Context, req engine.LookupRequest) (engine.LookupResult, error) {
	svc, err := l.connect(ctx)
	if err != nil {
		return engine.LookupResult{}, err
	}
	return svc.Lookup(ctx, req)
}

func (l *lazyService) Engines(ctx context.Context, vertical engine.Vertical) (engine.EnginesResult, error) {
	svc, err := l.connect(ctx)
	if err != nil {
		return engine.EnginesResult{}, err
	}
	return svc.Engines(ctx, vertical)
}

func (l *lazyService) Readiness(ctx context.Context) engine.ReadinessInfo {
	svc, err := l.connect(ctx)
	if err != nil {
		return engine.ReadinessInfo{Ready: false}
	}
	return svc.Readiness(ctx)
}
