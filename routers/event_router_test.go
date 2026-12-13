package routers

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"navmesh-go/services"

	"github.com/gin-gonic/gin"
)

func TestEventWebsocketTicketAuthMiddleware(t *testing.T) {
	gin.SetMode(gin.TestMode)

	r := gin.New()
	jwtCalled := false
	streamCalled := false
	r.GET("/events/ws",
		eventWebsocketTicketAuth(),
		skipIfWSTicketAuth(func(c *gin.Context) {
			jwtCalled = true
			c.Next()
		}),
		func(c *gin.Context) {
			streamCalled = true
			c.String(http.StatusOK, c.GetString("wsSubject"))
		},
	)

	// 1. Valid one-time ticket bypasses JWT middleware and authenticates once.
	ticket, _, err := services.DefaultEventWSTicketStore.Issue("alice")
	if err != nil {
		t.Fatalf("Issue ticket: %v", err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/events/ws?ticket="+ticket, nil)
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "alice" {
		t.Fatalf("valid ticket response = (%d, %q), want (200, alice)", rec.Code, rec.Body.String())
	}
	if jwtCalled || !streamCalled {
		t.Fatalf("expected jwtCalled=false streamCalled=true, got jwt=%t stream=%t", jwtCalled, streamCalled)
	}

	// 2. Replaying the same ticket is rejected with 401.
	streamCalled = false
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodGet, "/events/ws?ticket="+ticket, nil)
	r.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusUnauthorized || streamCalled {
		t.Fatalf("replayed ticket response = %d streamCalled=%t, want 401/false", rec2.Code, streamCalled)
	}

	// 3. Legacy fallback promotes ?token= to Authorization header and invokes JWT middleware.
	jwtCalled = false
	streamCalled = false
	var promotedAuth string
	rLegacy := gin.New()
	rLegacy.GET("/events/ws",
		eventWebsocketTicketAuth(),
		skipIfWSTicketAuth(func(c *gin.Context) {
			jwtCalled = true
			promotedAuth = c.GetHeader("Authorization")
			c.Next()
		}),
		func(c *gin.Context) {
			streamCalled = true
			c.Status(http.StatusOK)
		},
	)
	rec3 := httptest.NewRecorder()
	req3 := httptest.NewRequest(http.MethodGet, "/events/ws?token=legacy-jwt-xyz", nil)
	rLegacy.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusOK || !jwtCalled || !streamCalled || promotedAuth != "Bearer legacy-jwt-xyz" {
		t.Fatalf("legacy fallback got code=%d jwt=%t stream=%t auth=%q", rec3.Code, jwtCalled, streamCalled, promotedAuth)
	}
}
