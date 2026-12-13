package services

import (
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/wfu-work/nav-common-go-lib/global"
	"go.uber.org/zap"
	"golang.org/x/net/websocket"
)

type EventWebSocket struct {
	Hub            *EventHub
	AllowedOrigins []string
}

func NewEventWebSocket(hub *EventHub) *EventWebSocket {
	return &EventWebSocket{Hub: hub}
}

func (s *EventWebSocket) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if err := validateWebSocketOrigin(r, s.effectiveAllowedOrigins()); err != nil {
		if global.NAV_LOG != nil {
			global.NAV_LOG.Warn(
				"rejected cross-origin event websocket upgrade",
				zap.String("origin", r.Header.Get("Origin")),
				zap.String("host", r.Host),
				zap.Error(err),
			)
		}
		http.Error(w, "origin not allowed", http.StatusForbidden)
		return
	}
	server := websocket.Server{
		Handshake: func(config *websocket.Config, req *http.Request) error {
			origin, err := websocket.Origin(config, req)
			if err == nil {
				config.Origin = origin
			}
			return nil
		},
		Handler: s.handle,
	}
	server.ServeHTTP(w, r)
}

func (s *EventWebSocket) effectiveAllowedOrigins() []string {
	if s != nil && len(s.AllowedOrigins) > 0 {
		return s.AllowedOrigins
	}
	if global.NAV_VIPER == nil {
		return nil
	}
	raw := strings.TrimSpace(global.NAV_VIPER.GetString("navmesh.ws-allowed-origins"))
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	origins := make([]string, 0, len(parts))
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			origins = append(origins, trimmed)
		}
	}
	return origins
}

func validateWebSocketOrigin(req *http.Request, allowedOrigins []string) error {
	if req == nil {
		return errors.New("nil request")
	}
	rawOrigin := strings.TrimSpace(req.Header.Get("Origin"))
	if rawOrigin == "" {
		// Non-browser clients typically omit the Origin header.
		return nil
	}
	parsed, err := url.Parse(rawOrigin)
	if err != nil || parsed.Host == "" {
		return errors.New("invalid origin header")
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return errors.New("unsupported origin scheme")
	}
	originNormalized := scheme + "://" + strings.ToLower(parsed.Host)
	for _, allowed := range allowedOrigins {
		allowed = strings.TrimRight(strings.ToLower(strings.TrimSpace(allowed)), "/")
		if allowed == "" {
			continue
		}
		if allowed == "*" || allowed == originNormalized || allowed == strings.ToLower(parsed.Host) {
			return nil
		}
	}

	originHost := strings.ToLower(parsed.Host)
	for _, candidate := range requestTargetHosts(req) {
		if strings.EqualFold(originHost, candidate) {
			return nil
		}
		// Allow local development proxies (e.g. http://localhost:4200 -> 127.0.0.1:3007).
		if isLoopbackHost(originHost) && isLoopbackHost(candidate) {
			return nil
		}
	}
	return errors.New("cross-origin websocket connection denied")
}

func requestTargetHosts(req *http.Request) []string {
	hosts := make([]string, 0, 2)
	if host := strings.TrimSpace(req.Host); host != "" {
		hosts = append(hosts, host)
	}
	if forwarded := strings.TrimSpace(req.Header.Get("X-Forwarded-Host")); forwarded != "" {
		if idx := strings.Index(forwarded, ","); idx >= 0 {
			forwarded = forwarded[:idx]
		}
		if forwarded = strings.TrimSpace(forwarded); forwarded != "" {
			hosts = append(hosts, forwarded)
		}
	}
	return hosts
}

func isLoopbackHost(hostPort string) bool {
	host := strings.TrimSpace(hostPort)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(strings.ToLower(host), "[]")
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (s *EventWebSocket) handle(ws *websocket.Conn) {
	defer ws.Close()
	if s == nil || s.Hub == nil {
		return
	}
	ch := s.Hub.Subscribe()
	defer s.Hub.Unsubscribe(ch)

	clientDone := make(chan struct{})
	go func() {
		defer close(clientDone)
		var message string
		for {
			if err := websocket.Message.Receive(ws, &message); err != nil {
				return
			}
		}
	}()

	for {
		select {
		case <-clientDone:
			return
		case notification, ok := <-ch:
			if !ok {
				return
			}
			if err := websocket.JSON.Send(ws, notification); err != nil {
				return
			}
		}
	}
}
