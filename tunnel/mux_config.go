package tunnel

import (
	"io"
	"time"

	"github.com/hashicorp/yamux"
)

const (
	defaultYamuxKeepAlive          = 30 * time.Second
	defaultYamuxAcceptBacklog      = 512
	defaultYamuxStreamWindowBytes  = 1 << 20 // 1 MiB per stream for WAN/4G throughput
	defaultYamuxConnWriteTimeout   = 15 * time.Second
	defaultYamuxStreamOpenTimeout  = 15 * time.Second
	defaultYamuxStreamCloseTimeout = 30 * time.Second
)

// NewYamuxConfig returns a symmetric yamux configuration shared between
// navmesh-server and navmesh-client for multiplexed TLS-TCP tunnels.
func NewYamuxConfig(keepAlive time.Duration) *yamux.Config {
	if keepAlive <= 0 {
		keepAlive = defaultYamuxKeepAlive
	}
	cfg := yamux.DefaultConfig()
	cfg.AcceptBacklog = defaultYamuxAcceptBacklog
	cfg.EnableKeepAlive = true
	cfg.KeepAliveInterval = keepAlive
	cfg.ConnectionWriteTimeout = defaultYamuxConnWriteTimeout
	cfg.MaxStreamWindowSize = defaultYamuxStreamWindowBytes
	cfg.StreamOpenTimeout = defaultYamuxStreamOpenTimeout
	cfg.StreamCloseTimeout = defaultYamuxStreamCloseTimeout
	cfg.LogOutput = io.Discard
	return cfg
}
