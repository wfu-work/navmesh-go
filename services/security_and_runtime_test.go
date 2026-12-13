package services

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"navmesh-go/domains"
	"navmesh-go/utils"

	"github.com/glebarez/sqlite"
	commonDomains "github.com/wfu-work/nav-common-go-lib/domains"
	"gorm.io/gorm"
)

func openServicesTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite memory db: %v", err)
	}
	if err := db.AutoMigrate(
		&domains.Device{},
		&domains.DeviceToken{},
		&domains.DeviceConnection{},
		&domains.AccessPolicy{},
		&domains.MessageEmailConfig{},
		&domains.Setting{},
	); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	return db
}

func TestEventWSTicketStoreSingleUseAndTTL(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	store := NewEventWSTicketStore(30*time.Second, 2)
	store.now = func() time.Time { return now }

	ticket, expiresAt, err := store.Issue("admin")
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	if len(ticket) != 64 || expiresAt <= now.UnixMilli() {
		t.Fatalf("unexpected ticket=%q expiresAt=%d", ticket, expiresAt)
	}

	subject, ok := store.Consume(ticket)
	if !ok || subject != "admin" {
		t.Fatalf("first Consume = (%q, %t), want (admin, true)", subject, ok)
	}
	if _, ok := store.Consume(ticket); ok {
		t.Fatalf("second Consume should fail for single-use ticket")
	}

	expiring, _, err := store.Issue("ops")
	if err != nil {
		t.Fatalf("Issue expiring: %v", err)
	}
	now = now.Add(31 * time.Second)
	if _, ok := store.Consume(expiring); ok {
		t.Fatalf("expired ticket should not validate")
	}
}

func TestValidateWebSocketOrigin(t *testing.T) {
	tests := []struct {
		name      string
		host      string
		origin    string
		forwarded string
		allowed   []string
		wantErr   bool
	}{
		{name: "no origin header allowed", host: "navmesh.example.com", origin: ""},
		{name: "same origin https allowed", host: "navmesh.example.com", origin: "https://navmesh.example.com"},
		{name: "forwarded host match allowed", host: "127.0.0.1:3007", forwarded: "navmesh.example.com", origin: "https://navmesh.example.com"},
		{name: "loopback dev proxy allowed", host: "127.0.0.1:3007", origin: "http://localhost:4200"},
		{name: "cross-origin remote rejected", host: "navmesh.example.com", origin: "https://evil.attacker.test", wantErr: true},
		{name: "loopback origin targeting remote rejected", host: "navmesh.example.com", origin: "http://localhost:4200", wantErr: true},
		{name: "explicit allowlist matches", host: "navmesh.example.com", origin: "https://console.partner.test", allowed: []string{"https://console.partner.test"}},
		{name: "invalid scheme rejected", host: "navmesh.example.com", origin: "javascript://navmesh.example.com", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://"+tt.host+"/api/events/ws", nil)
			req.Host = tt.host
			if tt.origin != "" {
				req.Header.Set("Origin", tt.origin)
			}
			if tt.forwarded != "" {
				req.Header.Set("X-Forwarded-Host", tt.forwarded)
			}
			err := validateWebSocketOrigin(req, tt.allowed)
			if tt.wantErr && err == nil {
				t.Fatalf("expected origin validation error")
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("unexpected origin validation error: %v", err)
			}
		})
	}
}

func TestDeviceTokenServiceEncryptsAtRestAndMigratesLegacy(t *testing.T) {
	t.Cleanup(utils.ResetSecretKey)
	utils.SetSecretKey("services-test-encryption-key")

	db := openServicesTestDB(t)
	now := domains.NowMilli()
	dev := domains.Device{
		BaseDataEntity: commonDomains.BaseDataEntity{Guid: "dev-sec-1", CreateTime: now, UpdateTime: now},
		Sncode:         "SN-SEC-1",
		Alias:          "sec-dev",
		Status:         domains.DeviceStatusOnline,
	}
	if err := db.Create(&dev).Error; err != nil {
		t.Fatalf("create device: %v", err)
	}

	svc := DeviceTokenService{}.WithDB(db)
	created, err := svc.CreateToken(dev.Guid, CreateDeviceTokenRequest{Name: "primary"})
	if err != nil {
		t.Fatalf("CreateToken: %v", err)
	}
	if created.Token == "" {
		t.Fatalf("expected non-empty plaintext token in CreateToken result")
	}

	var stored domains.DeviceToken
	if err := db.Where("guid = ?", created.Item.Guid).First(&stored).Error; err != nil {
		t.Fatalf("load stored token: %v", err)
	}
	if !utils.IsEncryptedSecret(stored.Token) || strings.Contains(stored.Token, created.Token) {
		t.Fatalf("expected token column to be encrypted at rest, got %q", stored.Token)
	}

	if err := svc.Validate(dev.Guid, created.Token); err != nil {
		t.Fatalf("Validate created token: %v", err)
	}
	enabled, err := svc.EnabledTokenResult(dev.Guid)
	if err != nil || enabled.Token != created.Token {
		t.Fatalf("EnabledTokenResult = (%+v, %v), want token %q", enabled, err, created.Token)
	}

	if err := svc.Disable(dev.Guid, created.Item.Guid); err != nil {
		t.Fatalf("Disable token: %v", err)
	}
	if err := svc.Validate(dev.Guid, created.Token); err == nil {
		t.Fatalf("expected disabled token validation to fail even after prior cache hit")
	}

	// Seed a legacy plaintext token row and verify migration encrypts it.
	legacyPlain := "legacy_plain_device_token_abc"
	legacy := domains.DeviceToken{
		BaseDataEntity: commonDomains.BaseDataEntity{Guid: "tok-legacy-1", CreateTime: now, UpdateTime: now},
		DeviceGuid:     dev.Guid,
		Token:          legacyPlain,
		TokenHash:      utils.HashToken(legacyPlain),
		Name:           "legacy",
		Status:         domains.DeviceTokenStatusEnabled,
	}
	if err := db.Create(&legacy).Error; err != nil {
		t.Fatalf("seed legacy token: %v", err)
	}
	migrated, err := svc.MigratePlaintextTokens()
	if err != nil || migrated != 1 {
		t.Fatalf("MigratePlaintextTokens = (%d, %v), want (1, nil)", migrated, err)
	}
	var updatedLegacy domains.DeviceToken
	if err := db.Where("guid = ?", legacy.Guid).First(&updatedLegacy).Error; err != nil {
		t.Fatalf("reload legacy token: %v", err)
	}
	if !utils.IsEncryptedSecret(updatedLegacy.Token) {
		t.Fatalf("legacy token was not encrypted after migration")
	}
	decrypted, err := utils.DecryptSecret(updatedLegacy.Token)
	if err != nil || decrypted != legacyPlain {
		t.Fatalf("decrypted legacy token = (%q, %v), want %q", decrypted, err, legacyPlain)
	}
}

func TestMessageServiceEncryptsSMTPPasswordAndMigratesLegacy(t *testing.T) {
	t.Cleanup(utils.ResetSecretKey)
	utils.SetSecretKey("smtp-test-encryption-key")

	db := openServicesTestDB(t)
	svc := MessageService{}.WithDB(db)

	saved, err := svc.SaveEmailConfig(SaveMessageEmailConfigRequest{
		Name:       "ops-smtp",
		Host:       "smtp.example.com",
		Port:       465,
		Username:   "ops@example.com",
		Password:   "super-secret-smtp-auth",
		FromEmail:  "ops@example.com",
		Encryption: "ssl",
		IsDefault:  true,
		Status:     int(domains.StatusEnabled),
	})
	if err != nil {
		t.Fatalf("SaveEmailConfig: %v", err)
	}

	var stored domains.MessageEmailConfig
	if err := db.Where("guid = ?", saved.Guid).First(&stored).Error; err != nil {
		t.Fatalf("load smtp config: %v", err)
	}
	if !utils.IsEncryptedSecret(stored.Password) || strings.Contains(stored.Password, "super-secret-smtp-auth") {
		t.Fatalf("expected SMTP password encrypted at rest, got %q", stored.Password)
	}
	decrypted, err := utils.DecryptSecret(stored.Password)
	if err != nil || decrypted != "super-secret-smtp-auth" {
		t.Fatalf("DecryptSecret = (%q, %v)", decrypted, err)
	}

	// Legacy plaintext migration test.
	now := domains.NowMilli()
	legacy := domains.MessageEmailConfig{
		BaseDataEntity: commonDomains.BaseDataEntity{Guid: "smtp-legacy", CreateTime: now, UpdateTime: now},
		Name:           "legacy",
		Host:           "smtp.legacy.test",
		Port:           587,
		Password:       "legacy-smtp-pass",
		FromEmail:      "legacy@example.com",
		Status:         int(domains.StatusEnabled),
	}
	if err := db.Create(&legacy).Error; err != nil {
		t.Fatalf("seed legacy smtp config: %v", err)
	}
	migrated, err := svc.MigratePlaintextEmailPasswords()
	if err != nil || migrated != 1 {
		t.Fatalf("MigratePlaintextEmailPasswords = (%d, %v), want (1, nil)", migrated, err)
	}
}

func TestAccessPolicyServiceScopes(t *testing.T) {
	db := openServicesTestDB(t)
	now := domains.NowMilli()

	dev := domains.Device{
		BaseDataEntity: commonDomains.BaseDataEntity{Guid: "dev-pol-1", CreateTime: now, UpdateTime: now},
		Sncode:         "SN-POL-1",
		Alias:          "pol-dev",
		DeviceType:     "rain",
		GroupGuid:      "grp-1",
		Status:         domains.DeviceStatusOnline,
	}
	if err := db.Create(&dev).Error; err != nil {
		t.Fatalf("create device: %v", err)
	}

	svc := AccessPolicyService{}.WithDB(db)
	if !svc.IsAllowed(dev.Guid, "map-1", "ssh") || !svc.IsAllowed(dev.Guid, "map-1", "tcp") {
		t.Fatalf("expected default allow when no policies exist")
	}

	if _, err := svc.Save(SaveAccessPolicyRequest{
		Name:      "deny-tcp-on-group",
		Scope:     "group",
		TargetID:  "grp-1",
		AllowSSH:  true,
		AllowHTTP: true,
		AllowTCP:  false,
	}); err != nil {
		t.Fatalf("Save group policy: %v", err)
	}

	if !svc.IsAllowed(dev.Guid, "map-1", "ssh") {
		t.Fatalf("ssh should remain allowed")
	}
	if svc.IsAllowed(dev.Guid, "map-1", "tcp") {
		t.Fatalf("tcp should be denied by group policy")
	}

	if _, err := svc.Save(SaveAccessPolicyRequest{
		Name:      "deny-http-on-mapping",
		Scope:     "mapping",
		TargetID:  "map-1",
		AllowSSH:  true,
		AllowHTTP: false,
		AllowTCP:  true,
	}); err != nil {
		t.Fatalf("Save mapping policy: %v", err)
	}
	if svc.IsAllowed(dev.Guid, "map-1", "http") {
		t.Fatalf("http on map-1 should be denied by mapping policy")
	}
	if !svc.IsAllowed(dev.Guid, "map-2", "http") {
		t.Fatalf("http on map-2 should remain allowed")
	}
}

func TestLivenessRegistryAndTelemetrySampler(t *testing.T) {
	db := openServicesTestDB(t)
	now := domains.NowMilli()
	dev := domains.Device{
		BaseDataEntity: commonDomains.BaseDataEntity{Guid: "dev-live-1", CreateTime: now, UpdateTime: now},
		Sncode:         "SN-LIVE-1",
		Alias:          "live-dev",
		Status:         domains.DeviceStatusOffline,
	}
	if err := db.Create(&dev).Error; err != nil {
		t.Fatalf("create device: %v", err)
	}

	reg := NewLivenessRegistry(db)
	reg.Touch(dev.Guid, now)
	if reg.DirtyCount() != 1 {
		t.Fatalf("DirtyCount = %d, want 1", reg.DirtyCount())
	}
	if err := reg.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if reg.DirtyCount() != 0 {
		t.Fatalf("DirtyCount after Flush = %d, want 0", reg.DirtyCount())
	}
	var reloaded domains.Device
	if err := db.Where("guid = ?", dev.Guid).First(&reloaded).Error; err != nil {
		t.Fatalf("reload device: %v", err)
	}
	if reloaded.Status != domains.DeviceStatusOnline {
		t.Fatalf("device status after flush = %d, want online (%d)", reloaded.Status, domains.DeviceStatusOnline)
	}

	sampler := NewTelemetrySampler()
	if !sampler.ShouldPersist(dev.Guid, 1000, 5*time.Minute) {
		t.Fatalf("first telemetry sample should persist")
	}
	if sampler.ShouldPersist(dev.Guid, 2000, 5*time.Minute) {
		t.Fatalf("second telemetry sample within interval should be throttled")
	}
	if !sampler.ShouldPersist(dev.Guid, 1000+int64((6*time.Minute).Milliseconds()), 5*time.Minute) {
		t.Fatalf("telemetry sample after interval should persist")
	}
}

func TestRuntimePolicyLockFreeSnapshotAndLimits(t *testing.T) {
	policy := NewRuntimePolicy()
	custom := RuntimeSettings{
		MaxConcurrentSessions: 2,
		MaxDeviceSessions:     1,
		RateLimitPerMinute:    5,
		SessionIdleTimeout:    10 * time.Minute,
	}
	policy.settings.Store(&custom)
	policy.lastSettingsNs.Store(time.Now().UnixNano())

	if got := policy.IdleTimeout(); got != 10*time.Minute {
		t.Fatalf("IdleTimeout = %v, want 10m", got)
	}
	p1, err := policy.Acquire("dev-1", "10.0.0.1")
	if err != nil {
		t.Fatalf("Acquire p1: %v", err)
	}
	if _, err := policy.Acquire("dev-1", "10.0.0.1"); err == nil {
		t.Fatalf("expected max device sessions error on second dev-1 acquire")
	}
	p2, err := policy.Acquire("dev-2", "10.0.0.2")
	if err != nil {
		t.Fatalf("Acquire p2: %v", err)
	}
	if _, err := policy.Acquire("dev-3", "10.0.0.3"); err == nil {
		t.Fatalf("expected max concurrent sessions error on third acquire")
	}
	policy.Release(p1)
	policy.Release(p2)
}

func BenchmarkAccessPolicyIsAllowedCached(b *testing.B) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		b.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(&domains.Device{}, &domains.AccessPolicy{}); err != nil {
		b.Fatalf("automigrate: %v", err)
	}
	svc := AccessPolicyService{}.WithDB(db)
	_, _ = svc.Save(SaveAccessPolicyRequest{
		Name:      "allow-all",
		Scope:     "global",
		AllowSSH:  true,
		AllowHTTP: true,
		AllowTCP:  true,
	})
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if !svc.IsAllowed("dev-bench", "map-bench", "ssh") {
			b.Fatal("expected allowed")
		}
	}
}

func BenchmarkRuntimePolicySnapshot(b *testing.B) {
	policy := NewRuntimePolicy()
	custom := defaultRuntimeSettings()
	policy.settings.Store(&custom)
	policy.lastSettingsNs.Store(time.Now().UnixNano())
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			_ = policy.IdleTimeout()
		}
	})
}
