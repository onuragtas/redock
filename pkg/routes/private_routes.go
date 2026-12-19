package routes

import (
	"redock/app/controllers"
	"redock/pkg/middleware"

	"github.com/gofiber/fiber/v2"
)

// PrivateRoutes func for describe group of private routes (all require JWT).
func PrivateRoutes(a *fiber.App) {
	// Create routes group with JWT protection for all private routes.
	route := a.Group("/api/v1", middleware.JWTProtected())

	// Auth: current user from JWT
	route.Get("/auth/me", controllers.AuthMe)
	// Menus: kullanıcının görebileceği menü listesi (path, name, icon)
	route.Get("/menus", controllers.Menus)

	// Users (admin only)
	adminRoute := route.Group("/users", middleware.AdminOnly())
	adminRoute.Get("/", controllers.ListUsers)
	adminRoute.Post("/", controllers.CreateUser)
	adminRoute.Get("/menu-options", controllers.GetMenuOptions)
	adminRoute.Put("/:id", controllers.UpdateUser)
	adminRoute.Delete("/:id", controllers.DeleteUser)
	// User / token
	route.Post("/user/sign/out", controllers.UserSignOut)
	// Docker and stacks act on the host as root (files, containers, images,
	// self-update), so everything but the read-only listings is admin only.
	// A non-admin's menu restrictions are applied in the UI; this is what
	// actually keeps a non-admin account from becoming root.
	adminOnly := middleware.AdminOnly()
	// Docker
	route.Post("/docker/regenerate", adminOnly, controllers.Regenerate)
	route.Get("/docker/ip", controllers.GetLocalIp)
	route.Get("/docker/services", controllers.GetAllServices)
	route.Get("/docker/service_settings", adminOnly, controllers.GetServiceSettings)
	route.Post("/docker/service_settings", adminOnly, controllers.UpdateServiceSettings)
	route.Get("/docker/vhosts", controllers.GetAllVHosts)
	route.Post("/docker/star_vhost", adminOnly, controllers.StarVHost)
	route.Post("/docker/unstar_vhost", adminOnly, controllers.UnstarVHost)
	route.Post("/docker/get_vhost", adminOnly, controllers.GetVHostContent)
	route.Post("/docker/set_vhost", adminOnly, controllers.SetVHostContent)
	route.Post("/docker/delete_vhost", adminOnly, controllers.DeleteVHost)
	route.Post("/docker/vhost_env_mode", adminOnly, controllers.GetVHostEnvMode)
	route.Post("/docker/toggle_vhost_env", adminOnly, controllers.ToggleVHostEnvMode)
	route.Post("/docker/vhost_terminal_info", adminOnly, controllers.GetVHostTerminalInfo)
	route.Get("/docker/php_services", controllers.GetPhpServices)
	route.Post("/docker/create_vhost", adminOnly, controllers.CreateVHost)
	route.Get("/docker/devenv", adminOnly, controllers.GetDevEnv)
	route.Post("/docker/create_devenv", adminOnly, controllers.CreateDevEnv)
	route.Post("/docker/edit_devenv", adminOnly, controllers.EditDevEnv)
	route.Post("/docker/delete_devenv", adminOnly, controllers.DeleteDevEnv)
	route.Get("/docker/regenerate_devenv", adminOnly, controllers.RegenerateDevEnv)
	route.Get("/docker/install", adminOnly, controllers.Install)
	route.Get("/docker/add_xdebug", adminOnly, controllers.AddXDebug)
	route.Get("/docker/remove_xdebug", adminOnly, controllers.RemoveXDebug)
	route.Get("/docker/restart_nginx_httpd", adminOnly, controllers.RestartNginxHttpd)
	route.Get("/docker/self_update", adminOnly, controllers.SelfUpdate)
	route.Get("/docker/update_docker", adminOnly, controllers.UpdateDocker)
	route.Get("/docker/update_docker_images", adminOnly, controllers.UpdateDockerImages)
	route.Post("/docker/add_service", adminOnly, controllers.AddService)
	route.Post("/docker/remove_service", adminOnly, controllers.RemoveService)

	// Stacks orchestration (docker-compose-free, repository-based)
	route.Get("/stacks/catalog", controllers.StacksCatalog)
	route.Get("/stacks/status", controllers.StacksStatus)
	route.Post("/stacks/up", adminOnly, controllers.StacksUp)
	route.Post("/stacks/down", adminOnly, controllers.StacksDown)
	route.Post("/stacks/restart", adminOnly, controllers.StacksRestart)
	route.Get("/stacks/repositories", adminOnly, controllers.StacksListRepositories)
	route.Post("/stacks/repositories/sync", adminOnly, controllers.StacksSyncRepositories)
	route.Get("/stacks/env", adminOnly, controllers.StacksGetEnv)
	route.Post("/stacks/env", adminOnly, controllers.StacksSaveEnv)
	route.Get("/stacks/devenv/settings", adminOnly, controllers.StacksGetDevEnvSettings)
	route.Post("/stacks/repositories", adminOnly, controllers.StacksAddRepository)
	route.Post("/stacks/repositories/update", adminOnly, controllers.StacksUpdateRepository)
	route.Post("/stacks/repositories/toggle", adminOnly, controllers.StacksToggleRepository)
	route.Post("/stacks/repositories/remove", adminOnly, controllers.StacksRemoveRepository)
	route.Post("/stacks/repositories/upload", adminOnly, controllers.StacksUploadRepository)
	route.Post("/stacks/services", adminOnly, controllers.StacksAddService)
	route.Post("/stacks/services/update", adminOnly, controllers.StacksUpdateService)
	route.Post("/stacks/services/remove", adminOnly, controllers.StacksRemoveService)
	route.Post("/stacks/devenv/settings", adminOnly, controllers.StacksSaveDevEnvSettings)
}
