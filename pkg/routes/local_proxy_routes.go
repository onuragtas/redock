package routes

import (
	"redock/app/controllers"
	"redock/pkg/middleware"

	"github.com/gofiber/fiber/v2"
)

// LocalProxyRoutes func for describe group of private routes (JWT protected).
func LocalProxyRoutes(a *fiber.App) {
	// Opens listeners and forwards to any address: admin only.
	route := a.Group("/api/v1/local_proxy", middleware.JWTProtected(), middleware.AdminOnly())

	route.Post("/create", controllers.LocalProxyCreate)
	route.Get("/list", controllers.LocalProxyList)
	route.Post("/start", controllers.LocalProxyStart)
	route.Post("/stop", controllers.LocalProxyStop)
	route.Post("/delete", controllers.LocalProxyDelete)
	route.Get("/start_all", controllers.LocalProxyStartAll)
}
