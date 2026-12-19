package routes

import (
	"redock/app/controllers"
	"redock/pkg/middleware"

	"github.com/gofiber/fiber/v2"
)

// PHPXDebugAdapterRoutes func for describe group of private routes (JWT protected).
func PHPXDebugAdapterRoutes(a *fiber.App) {
	// Opens listeners and forwards to any address: admin only.
	route := a.Group("/api/v1/php_xdebug_adapter", middleware.JWTProtected(), middleware.AdminOnly())

	route.Get("/settings", controllers.GetXDebugAdapterSettings)
	route.Post("/add", controllers.AddXDebugAdapterListener)
	route.Post("/remove", controllers.RemoveXDebugAdapterListener)
	route.Get("/start", controllers.XDebugAdapterStart)
	route.Get("/stop", controllers.XDebugAdapterStop)
	route.Post("/update", controllers.UpdateXDebugAdapterConfiguration)
}
