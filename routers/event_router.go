package routers

import (
	"net/http"
	"strings"

	"navmesh-go/services"

	"github.com/gin-gonic/gin"
	"github.com/wfu-work/nav-common-go-lib/middlewares"
)

const wsTicketAuthContextKey = "navmesh_ws_ticket_authenticated"

type EventRouter struct{}

func (e *EventRouter) InitEventRouter(publicGroup *gin.RouterGroup, privateGroup *gin.RouterGroup) {
	streamGroup := publicGroup.Group("events")
	streamGroup.Use(
		eventWebsocketTicketAuth(),
		skipIfWSTicketAuth(middlewares.JWTAuth()),
		skipIfWSTicketAuth(middlewares.CasbinHandler()),
	)
	{
		streamGroup.GET("ws", eventApi.Stream)
	}

	group := privateGroup.Group("events")
	{
		group.GET("list", eventApi.List)
		group.POST("ws-ticket", eventApi.CreateWSTicket)
		group.POST("ack-all", eventApi.AckAll)
		group.POST(":guid/ack", eventApi.Ack)
		group.POST(":guid/close", eventApi.Close)
	}
}

func eventWebsocketTicketAuth() gin.HandlerFunc {
	return func(c *gin.Context) {
		if ticket := strings.TrimSpace(c.Query("ticket")); ticket != "" {
			subject, ok := services.DefaultEventWSTicketStore.Consume(ticket)
			if !ok {
				c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"code": http.StatusUnauthorized, "msg": "invalid or expired websocket ticket"})
				return
			}
			c.Set(wsTicketAuthContextKey, true)
			c.Set("wsSubject", subject)
			c.Next()
			return
		}
		// Legacy fallback: allow Authorization header or ?token= query param for
		// older frontend bundles while still enforcing JWT + Casbin checks.
		if token := strings.TrimSpace(c.Query("token")); token != "" && strings.TrimSpace(c.GetHeader("Authorization")) == "" {
			c.Request.Header.Set("Authorization", "Bearer "+token)
		}
		c.Next()
	}
}

func skipIfWSTicketAuth(next gin.HandlerFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.GetBool(wsTicketAuthContextKey) {
			c.Next()
			return
		}
		next(c)
	}
}
