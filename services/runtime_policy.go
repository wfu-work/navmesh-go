package services

import (
	"errors"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wfu-work/nav-common-go-lib/global"
)

const runtimeSettingsCacheTTL = 5 * time.Second

type SessionPermit struct {
	DeviceGuid string
	SourceIP   string
}

type RuntimePolicy struct {
	mu             sync.Mutex
	total          int
	byDevice       map[string]int
	sourceHits     map[string][]time.Time
	lastHitSweep   time.Time
	refreshMu      sync.Mutex
	lastSettingsNs atomic.Int64
	settings       atomic.Pointer[RuntimeSettings]
}

type RuntimeSettings struct {
	MaxConcurrentSessions int
	MaxDeviceSessions     int
	RateLimitPerMinute    int
	SessionIdleTimeout    time.Duration
}

func NewRuntimePolicy() *RuntimePolicy {
	policy := &RuntimePolicy{
		byDevice:   make(map[string]int),
		sourceHits: make(map[string][]time.Time),
	}
	defaults := defaultRuntimeSettings()
	policy.settings.Store(&defaults)
	return policy
}

func (p *RuntimePolicy) Acquire(deviceGuid, sourceIP string) (*SessionPermit, error) {
	deviceGuid = strings.TrimSpace(deviceGuid)
	sourceIP = strings.TrimSpace(sourceIP)
	settings := p.currentSettings()
	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sweepSourceHitsLocked(now)
	if settings.RateLimitPerMinute > 0 && sourceIP != "" {
		windowStart := now.Add(-time.Minute)
		hits := p.sourceHits[sourceIP]
		kept := hits[:0]
		for _, hit := range hits {
			if hit.After(windowStart) {
				kept = append(kept, hit)
			}
		}
		if len(kept) >= settings.RateLimitPerMinute {
			p.sourceHits[sourceIP] = kept
			return nil, errors.New("rate limit exceeded")
		}
		p.sourceHits[sourceIP] = append(kept, now)
	}
	if settings.MaxConcurrentSessions > 0 && p.total >= settings.MaxConcurrentSessions {
		return nil, errors.New("max concurrent sessions exceeded")
	}
	if settings.MaxDeviceSessions > 0 && deviceGuid != "" && p.byDevice[deviceGuid] >= settings.MaxDeviceSessions {
		return nil, errors.New("max device sessions exceeded")
	}
	p.total++
	if deviceGuid != "" {
		p.byDevice[deviceGuid]++
	}
	return &SessionPermit{DeviceGuid: deviceGuid, SourceIP: sourceIP}, nil
}

func (p *RuntimePolicy) sweepSourceHitsLocked(now time.Time) {
	if !p.lastHitSweep.IsZero() && now.Sub(p.lastHitSweep) < time.Minute {
		return
	}
	windowStart := now.Add(-time.Minute)
	for sourceIP, hits := range p.sourceHits {
		kept := hits[:0]
		for _, hit := range hits {
			if hit.After(windowStart) {
				kept = append(kept, hit)
			}
		}
		if len(kept) == 0 {
			delete(p.sourceHits, sourceIP)
			continue
		}
		p.sourceHits[sourceIP] = kept
	}
	p.lastHitSweep = now
}

func (p *RuntimePolicy) Release(permit *SessionPermit) {
	if permit == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.total > 0 {
		p.total--
	}
	if permit.DeviceGuid != "" && p.byDevice[permit.DeviceGuid] > 0 {
		p.byDevice[permit.DeviceGuid]--
		if p.byDevice[permit.DeviceGuid] == 0 {
			delete(p.byDevice, permit.DeviceGuid)
		}
	}
}

func (p *RuntimePolicy) IdleTimeout() time.Duration {
	return p.currentSettings().SessionIdleTimeout
}

func (p *RuntimePolicy) Snapshot() RuntimeSettings {
	return p.currentSettings()
}

// InvalidateSettings forces the next read to reload runtime settings from DB/cache.
func (p *RuntimePolicy) InvalidateSettings() {
	if p == nil {
		return
	}
	p.lastSettingsNs.Store(0)
}

func (p *RuntimePolicy) currentSettings() RuntimeSettings {
	nowNs := time.Now().UnixNano()
	if cur := p.settings.Load(); cur != nil && p.lastSettingsNs.Load() > 0 && nowNs-p.lastSettingsNs.Load() < runtimeSettingsCacheTTL.Nanoseconds() {
		return *cur
	}
	p.refreshMu.Lock()
	defer p.refreshMu.Unlock()
	nowNs = time.Now().UnixNano()
	if cur := p.settings.Load(); cur != nil && p.lastSettingsNs.Load() > 0 && nowNs-p.lastSettingsNs.Load() < runtimeSettingsCacheTTL.Nanoseconds() {
		return *cur
	}
	loaded := loadRuntimeSettings()
	p.settings.Store(&loaded)
	p.lastSettingsNs.Store(time.Now().UnixNano())
	return loaded
}

func loadRuntimeSettings() RuntimeSettings {
	settings := defaultRuntimeSettings()
	if global.NAV_DB == nil {
		return settings
	}
	settings.MaxConcurrentSessions = settingIntValue("max_concurrent_sessions", settings.MaxConcurrentSessions)
	settings.MaxDeviceSessions = settingIntValue("max_device_sessions", settings.MaxDeviceSessions)
	settings.RateLimitPerMinute = settingIntValue("rate_limit_per_minute", settings.RateLimitPerMinute)
	settings.SessionIdleTimeout = settingDurationValue("session_idle_timeout", settings.SessionIdleTimeout)
	return settings
}

func defaultRuntimeSettings() RuntimeSettings {
	return RuntimeSettings{
		MaxConcurrentSessions: 0,
		MaxDeviceSessions:     0,
		RateLimitPerMinute:    0,
		SessionIdleTimeout:    30 * time.Minute,
	}
}

func settingIntValue(key string, def int) int {
	raw := strings.TrimSpace(ServiceGroupApp.SettingService.Value(key, ""))
	if raw == "" {
		return def
	}
	value, err := strconv.Atoi(raw)
	if err != nil {
		return def
	}
	return value
}

func settingDurationValue(key string, def time.Duration) time.Duration {
	raw := strings.TrimSpace(ServiceGroupApp.SettingService.Value(key, ""))
	if raw == "" {
		return def
	}
	value, err := time.ParseDuration(raw)
	if err != nil || value <= 0 {
		return def
	}
	return value
}

var DefaultRuntimePolicy = NewRuntimePolicy()
