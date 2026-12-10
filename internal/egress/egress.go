// Package egress implements outbound network controllers for direct host dialing
// and fail-closed userspace WireGuard (wireguard-go netstack) tunnels.
package egress

import (
	"context"
	"log/slog"
	"net"
	"time"

	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/serr"
)

const directKeepAlive = 30 * time.Second

// DirectController implements engine.EgressController over the host's standard network stack.
type DirectController struct{}

var _ engine.EgressController = (*DirectController)(nil)

// NewDirectController returns a DirectController using standard TCP keep-alives.
func NewDirectController() *DirectController {
	return &DirectController{}
}

// Mode returns "direct".
func (*DirectController) Mode() string {
	return string(config.EgressDirect)
}

// DialContext connects to addr over network using a standard net.Dialer with a 30 s keep-alive.
func (*DirectController) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	d := net.Dialer{KeepAlive: directKeepAlive}
	return d.DialContext(ctx, network, addr)
}

// Status reports the direct egress controller as healthy.
func (*DirectController) Status(_ context.Context) engine.EgressStatus {
	return engine.EgressStatus{
		Mode:    string(config.EgressDirect),
		Healthy: true,
		Detail:  "direct host network",
	}
}

// Close is a no-op for DirectController.
func (*DirectController) Close() error {
	return nil
}

// NewController constructs the engine.EgressController configured by cfg.
//
// For config.EgressWireGuard, failures loading or starting the tunnel return serr.CodeEgressUnavailable
// so callers fail closed without falling back to the host network.
func NewController(ctx context.Context, cfg config.Config, logger *slog.Logger) (engine.EgressController, error) {
	switch cfg.Egress {
	case "", config.EgressDirect:
		return NewDirectController(), nil
	case config.EgressWireGuard:
		wgCfg, err := LoadWireGuardConfig(cfg.WGConfigPath)
		if err != nil {
			return nil, serr.Wrap(serr.CodeEgressUnavailable, "load wireguard config", err)
		}
		ctrl, err := NewWireGuardController(ctx, wgCfg, logger)
		if err != nil {
			return nil, serr.Wrap(serr.CodeEgressUnavailable, "start wireguard egress", err)
		}
		return ctrl, nil
	default:
		return nil, serr.New(serr.CodeEgressUnavailable, "unsupported egress mode "+string(cfg.Egress))
	}
}
