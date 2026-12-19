package routes

import (
	"redock/app/controllers"
	"redock/pkg/middleware"

	"github.com/gofiber/fiber/v2"
)

// TunnelServerRoutes — tunnel server administration: config, tunnel users
// (approval), agents and their assignments. Panel JWT of an admin only.
// Prefix: /api/v1/tunnel/server and /api/v1/tunnel/agents
func TunnelServerRoutes(a *fiber.App) {
	api := a.Group("/api/v1")
	server := api.Group("/tunnel/server", middleware.JWTProtected(), middleware.AdminOnly())
	server.Get("/config", controllers.TunnelServerGetConfig)
	server.Patch("/config", controllers.TunnelServerUpdateConfig)
	server.Get("/users", controllers.TunnelServerListUsers)
	server.Post("/users/:id/approve", controllers.TunnelServerApproveUser)
	server.Post("/users/:id/disable", controllers.TunnelServerDisableUser)
	server.Delete("/users/:id", controllers.TunnelServerDeleteUser)

	agents := api.Group("/tunnel/agents", middleware.JWTProtected(), middleware.AdminOnly())
	agents.Post("/enrollments", controllers.TunnelCreateAgentEnrollment)
	agents.Get("/", controllers.TunnelListAgents)
	agents.Delete("/:id", controllers.TunnelDeleteAgent)
	agents.Get("/:id/assignments", controllers.TunnelListAgentAssignments)
	agents.Post("/:id/assignments", controllers.TunnelCreateAgentAssignment)
	agents.Put("/:id/assignments/:asgId", controllers.TunnelUpdateAgentAssignment)
	agents.Delete("/:id/assignments/:asgId", controllers.TunnelDeleteAgentAssignment)
}

// TunnelClientRoutes — this Redock as a tunnel client: federation servers,
// proxying to them, and this device's agent enrollment. Panel JWT of an admin only.
// Prefix: /api/v1/tunnel/client
func TunnelClientRoutes(a *fiber.App) {
	api := a.Group("/api/v1")
	client := api.Group("/tunnel/client", middleware.JWTProtected(), middleware.AdminOnly())
	client.Get("/check-login", controllers.CheckUser)
	client.Get("/logout", controllers.TunnelLogout)
	client.Get("/user-info", controllers.TunnelUserInfo)
	// Federation: eklenen tünel sunucuları
	client.Get("/servers", controllers.TunnelServerListServers)
	client.Post("/servers", controllers.TunnelServerCreateServer)
	client.Patch("/servers/:id", controllers.TunnelServerUpdateServer)
	client.Delete("/servers/:id", controllers.TunnelServerDeleteServer)
	client.Get("/credentials", controllers.TunnelCredentialList)
	client.Post("/credentials", controllers.TunnelCredentialSave)
	client.Post("/auth/prepare", controllers.TunnelAuthPrepare)
	// Proxy: server_id ile harici sunucuya istek
	client.Get("/proxy/domains", controllers.TunnelProxyDomainsList)
	client.Post("/proxy/domains", controllers.TunnelProxyDomainCreate)
	client.Delete("/proxy/domains/:id", controllers.TunnelProxyDomainDelete)
	client.Get("/proxy/list", controllers.TunnelProxyList)
	client.Post("/proxy/add", controllers.TunnelProxyAdd)
	client.Post("/proxy/delete", controllers.TunnelProxyDelete)
	client.Post("/proxy/start", controllers.TunnelProxyStart)
	client.Post("/proxy/stop", controllers.TunnelProxyStop)
	client.Post("/proxy/renew", controllers.TunnelProxyRenew)
	// This device as a remote agent (enrollment + allowed targets)
	client.Get("/agent", controllers.TunnelLocalAgentStatus)
	client.Post("/agent/enroll", controllers.TunnelLocalAgentEnroll)
	client.Put("/agent/allowed-targets", controllers.TunnelLocalAgentSetTargets)
	client.Delete("/agent", controllers.TunnelLocalAgentUnenroll)
}

// TunnelApiRoutes — what tunnel users and agents call on the server, with no
// panel JWT. Each handler authenticates itself:
//   - domains/renew: tunnel user token (approved user, own domains only) or an
//     admin's panel token
//   - agent/*: one-time enrollment code, then agent id + secret
//
// There is deliberately no endpoint that makes the server itself open a tunnel.
// Prefix: /api/v1/tunnel
func TunnelApiRoutes(a *fiber.App) {
	api := a.Group("/api/v1")
	tunnel := api.Group("/tunnel")
	tunnel.Get("/domains", controllers.TunnelServerListDomains)
	tunnel.Post("/domains", controllers.TunnelServerCreateDomain)
	tunnel.Delete("/domains/:id", controllers.TunnelServerDeleteDomain)
	tunnel.Post("/renew", controllers.TunnelRenew)

	tunnel.Post("/agent/enroll", controllers.TunnelAgentEnroll)
	tunnel.Post("/agent/token", controllers.TunnelAgentToken)
	tunnel.Get("/agent/assignments", controllers.TunnelAgentAssignments)
}
