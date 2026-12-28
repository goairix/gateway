// Package otlp adapts gateway exporter settings to the shared OTLP signals.
package otlp

import (
	"strings"

	"github.com/goairix/gateway/internal/config"
	"github.com/goairix/observability"
)

// Transport preserves the gateway's plaintext host:port endpoints and gRPC default.
func Transport(cfg config.ExporterConfig) (observability.Protocol, string) {
	protocol := observability.ProtocolGRPC
	if cfg.Protocol == "http" || cfg.Protocol == string(observability.ProtocolHTTPProtobuf) {
		protocol = observability.ProtocolHTTPProtobuf
	}
	endpoint := cfg.Endpoint
	if endpoint != "" && !strings.Contains(endpoint, "://") {
		endpoint = "http://" + endpoint
	}
	return protocol, endpoint
}
