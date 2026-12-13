package httpgateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"navmesh-go/domains"

	"github.com/glebarez/sqlite"
	commonDomains "github.com/wfu-work/nav-common-go-lib/domains"
	"gorm.io/gorm"
)

func openHTTPGatewayTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite memory db: %v", err)
	}
	if err := db.AutoMigrate(
		&domains.Device{},
		&domains.PortMapping{},
		&domains.AccessPolicy{},
		&domains.HttpAccessLog{},
		&domains.TunnelSession{},
	); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	return db
}

func TestRouteStoreReloadAndPolicyEvaluation(t *testing.T) {
	db := openHTTPGatewayTestDB(t)
	now := domains.NowMilli()

	dev := domains.Device{
		BaseDataEntity: commonDomains.BaseDataEntity{Guid: "dev-1", CreateTime: now, UpdateTime: now},
		Sncode:         "SN-001",
		Alias:          "dev01",
		DeviceType:     "rain",
		GroupGuid:      "grp-rain",
		Status:         domains.DeviceStatusOnline,
	}
	if err := db.Create(&dev).Error; err != nil {
		t.Fatalf("create device: %v", err)
	}
	mapping := domains.PortMapping{
		BaseDataEntity: commonDomains.BaseDataEntity{Guid: "map-1", CreateTime: now, UpdateTime: now},
		DeviceGuid:     dev.Guid,
		Name:           "web",
		Protocol:       "http",
		PublicHost:     "dev01.qx.navfirst.com",
		TargetHost:     "127.0.0.1",
		TargetPort:     7090,
		Status:         int(domains.StatusEnabled),
	}
	if err := db.Create(&mapping).Error; err != nil {
		t.Fatalf("create mapping: %v", err)
	}

	store := NewRouteStore(db)
	if err := store.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	route, ok := store.Lookup("DEV01.QX.NAVFIRST.COM:443")
	if !ok {
		t.Fatalf("expected route lookup to normalize case and port")
	}
	if !route.AllowHTTP || route.Mapping.TargetPort != 7090 {
		t.Fatalf("unexpected cached route: %+v", route)
	}

	// Add denying policy on device group and reload.
	policy := domains.AccessPolicy{
		BaseDataEntity: commonDomains.BaseDataEntity{Guid: "pol-1", CreateTime: now, UpdateTime: now},
		Name:           "deny-rain-http",
		Scope:          "group",
		TargetID:       "grp-rain",
		AllowSSH:       true,
		AllowHTTP:      false,
		AllowTCP:       true,
		Status:         int(domains.StatusEnabled),
	}
	if err := db.Create(&policy).Error; err != nil {
		t.Fatalf("create policy: %v", err)
	}
	if err := store.Reload(); err != nil {
		t.Fatalf("Reload after policy: %v", err)
	}
	route, ok = store.Lookup("dev01.qx.navfirst.com")
	if !ok || route.AllowHTTP {
		t.Fatalf("expected AllowHTTP=false after group deny policy, got ok=%t allow=%t", ok, route.AllowHTTP)
	}
}

func TestAccessLogWriterBatchesAndTruncatesUTF8(t *testing.T) {
	db := openHTTPGatewayTestDB(t)
	writer := NewAccessLogWriter(db, 32, 2, 20*time.Millisecond)
	writer.Start()

	longCJK := strings.Repeat("设备访问路径", 200)
	truncated := truncateUTF8(longCJK, 32)
	if len(truncated) > 32 || !utf8.ValidString(truncated) {
		t.Fatalf("truncateUTF8 produced invalid UTF-8 or exceeded limit: len=%d valid=%t", len(truncated), utf8.ValidString(truncated))
	}

	for i := 0; i < 3; i++ {
		if !writer.Enqueue(mappingLogInput{
			MappingGuid: "map-1",
			DeviceGuid:  "dev-1",
			Host:        "dev01.qx.navfirst.com",
			Method:      "GET",
			Path:        "/api/status",
			StatusCode:  200,
		}) {
			t.Fatalf("enqueue %d failed", i)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := writer.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	stats := writer.Stats()
	if stats.Written != 3 || stats.Dropped != 0 {
		t.Fatalf("unexpected writer stats: %+v", stats)
	}
	var count int64
	if err := db.Model(&domains.HttpAccessLog{}).Count(&count).Error; err != nil {
		t.Fatalf("count logs: %v", err)
	}
	if count != 3 {
		t.Fatalf("persisted rows = %d, want 3", count)
	}
}

func TestForwardedHeadersAndErrorPageEscaping(t *testing.T) {
	inReq := httptest.NewRequest(http.MethodGet, "http://dev01.qx.navfirst.com/hello", nil)
	inReq.Header.Set("X-Forwarded-Proto", "https, http")
	outReq := inReq.Clone(context.Background())

	pr := &httputil.ProxyRequest{In: inReq, Out: outReq}
	setForwardedHeaders(pr, "dev01.qx.navfirst.com", "203.0.113.5")

	if got := outReq.Header.Get("X-Forwarded-Proto"); got != "https" {
		t.Fatalf("X-Forwarded-Proto = %q, want https", got)
	}
	if got := outReq.Header.Get("X-Forwarded-Port"); got != "443" {
		t.Fatalf("X-Forwarded-Port = %q, want 443", got)
	}
	if got := outReq.Header.Get("X-Real-IP"); got != "203.0.113.5" {
		t.Fatalf("X-Real-IP = %q, want 203.0.113.5", got)
	}

	rec := httptest.NewRecorder()
	renderGatewayErrorPage(rec, gatewayErrorPage{
		StatusCode: http.StatusNotFound,
		Title:      "映射不存在",
		Host:       "<script>alert(1)</script>",
		Path:       "/test",
	})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "<script>alert(1)</script>") {
		t.Fatalf("error page failed to HTML-escape host field")
	}
}

func TestSessionWriterCoalescesAndPersistsSessions(t *testing.T) {
	db := openHTTPGatewayTestDB(t)
	writer := NewSessionWriter(db, 32, 10, 20*time.Millisecond)
	writer.Start()

	now := domains.NowMilli()
	// Coalesced create + close within the same batch -> 1 INSERT with final state.
	writer.Enqueue(sessionWriteOp{
		session: domains.TunnelSession{
			Guid:        "sess-coalesce-1",
			DeviceGuid:  "dev-1",
			SessionType: "http",
			PublicHost:  "dev01.qx.navfirst.com",
			Status:      int(domains.StatusEnabled),
			StartTime:   now,
			CreateTime:  now,
			UpdateTime:  now,
		},
	})
	writer.Enqueue(sessionWriteOp{
		isClose:          true,
		guid:             "sess-coalesce-1",
		bytesIn:          128,
		bytesOut:         4096,
		endTime:          now + 50,
		disconnectReason: "closed",
	})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := writer.Stop(ctx); err != nil {
		t.Fatalf("Stop SessionWriter: %v", err)
	}

	var stored domains.TunnelSession
	if err := db.Where("guid = ?", "sess-coalesce-1").First(&stored).Error; err != nil {
		t.Fatalf("load coalesced session: %v", err)
	}
	if stored.Status != int(domains.StatusDisabled) || stored.BytesIn != 128 || stored.BytesOut != 4096 || stored.DisconnectReason != "closed" {
		t.Fatalf("unexpected coalesced session: %+v", stored)
	}
}
