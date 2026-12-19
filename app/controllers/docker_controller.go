package controllers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"redock/devenv"
	docker_manager "redock/docker-manager"
	"redock/selfupdate"
	"runtime"
	"strings"
	"syscall"

	"github.com/gofiber/fiber/v2"
	"github.com/kardianos/osext"
)

// Regenerate method to create a new user.
// @Description Create a new user.
// @Summary create a new user
// @Tags User
// @Accept json
// @Produce json
// @Param email body string true "Email"
// @Param password body string true "Password"
// @Param user_role body string true "User role"
// @Success 200 {object} models.User
// @Router /v1/docker/env [get]
func Regenerate(c *fiber.Ctx) error {
	manager := docker_manager.GetDockerManager()
	manager.RegenerateXDebugConf()
	return c.Status(fiber.StatusOK).JSON(fiber.Map{
		"error": false,
		"msg":   nil,
		"data":  fiber.Map{},
	})
}

// GetLocalIp method to create a new user.
// @Description Create a new user.
// @Summary create a new user
// @Tags User
// @Accept json
// @Produce json
// @Param email body string true "Email"
// @Param password body string true "Password"
// @Param user_role body string true "User role"
// @Success 200 {object} models.User
// @Router /v1/docker/env [get]
func GetLocalIp(c *fiber.Ctx) error {
	manager := docker_manager.GetDockerManager()
	localIp := manager.GetLocalIP()
	return c.Status(fiber.StatusOK).JSON(fiber.Map{
		"error": false,
		"msg":   nil,
		"data": fiber.Map{
			"ip": localIp,
		},
	})
}

// GetAllServices method to create a new user.
// @Description Create a new user.
// @Summary create a new user
// @Tags User
// @Accept json
// @Produce json
// @Param email body string true "Email"
// @Param password body string true "Password"
// @Param user_role body string true "User role"
// @Success 200 {object} models.User
// @Router /v1/docker/env [get]
func GetAllServices(c *fiber.Ctx) error {
	type Service struct {
		ContainerName string   `json:"container_name"`
		Links         []string `json:"links"`
		DependsOn     []string `json:"depends_on"`
		Image         string   `json:"image"`
		Active        bool     `json:"active"`
	}

	var services []Service

	// Native engine is the single source of truth: list the catalog and reflect
	// real container running state.
	if m, err := stacksManager(); err == nil {
		status, _ := m.Status(context.Background())
		for _, s := range status {
			services = append(services, Service{
				ContainerName: s.Name,
				Active:        s.Running,
			})
		}
	}

	return c.Status(fiber.StatusOK).JSON(fiber.Map{
		"error": false,
		"msg":   nil,
		"data": fiber.Map{
			"all_services": services,
		},
	})
}

// GetServiceSettings exposes docker service customization inputs.
func GetServiceSettings(c *fiber.Ctx) error {
	manager := docker_manager.GetDockerManager()
	settings := manager.GetServiceSettings()
	metadata := manager.ListServiceMetadata()

	return c.Status(fiber.StatusOK).JSON(fiber.Map{
		"error": false,
		"msg":   nil,
		"data": fiber.Map{
			"settings": settings,
			"services": metadata,
		},
	})
}

// UpdateServiceSettings lets contributors store container prefixes and port overrides.
func UpdateServiceSettings(c *fiber.Ctx) error {
	type Request struct {
		ContainerNamePrefix string                                     `json:"container_name_prefix"`
		Overrides           map[string]*docker_manager.ServiceOverride `json:"overrides"`
	}

	request := &Request{}
	if err := c.BodyParser(request); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": true,
			"msg":   err.Error(),
		})
	}

	manager := docker_manager.GetDockerManager()
	filteredOverrides := make(map[string]*docker_manager.ServiceOverride)
	for name, override := range request.Overrides {
		if _, ok := manager.GetService(name); !ok || override == nil {
			continue
		}
		filteredOverrides[name] = override
	}

	settings := &docker_manager.ServiceSettings{
		ContainerNamePrefix: request.ContainerNamePrefix,
		Overrides:           filteredOverrides,
	}

	if err := manager.SaveServiceSettings(settings); err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": true,
			"msg":   err.Error(),
		})
	}

	go manager.ReapplyServiceSettings()

	return c.Status(fiber.StatusOK).JSON(fiber.Map{
		"error": false,
		"msg":   nil,
		"data": fiber.Map{
			"settings": manager.GetServiceSettings(),
		},
	})
}

// GetAllVHosts method to create a new user.
// @Description Create a new user.
// @Summary create a new user
// @Tags User
// @Accept json
// @Produce json
// @Param email body string true "Email"
// @Param password body string true "Password"
// @Param user_role body string true "User role"
// @Success 200 {object} models.User
// @Router /v1/docker/env [get]
func GetAllVHosts(c *fiber.Ctx) error {

	manager := docker_manager.GetDockerManager()
	list, starred := manager.Virtualhost.VirtualHostsWithStarred()

	return c.Status(fiber.StatusOK).JSON(fiber.Map{
		"error":   false,
		"msg":     nil,
		"data":    list,
		"starred": starred,
	})
}

// StarVHost adds a virtual host to the starred list
// @Description Star a virtual host to show it at the top of the list
// @Summary Star a virtual host
// @Tags VirtualHost
// @Accept json
// @Produce json
// @Param path body string true "Path to virtual host configuration file"
// @Success 200 {object} fiber.Map
// @Router /v1/docker/star_vhost [post]
func StarVHost(c *fiber.Ctx) error {
	type Parameter struct {
		Path string `json:"path"`
	}

	model := &Parameter{}
	if err := c.BodyParser(model); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": true,
			"msg":   err.Error(),
		})
	}

	manager := docker_manager.GetDockerManager()
	err := manager.Virtualhost.StarVHost(model.Path)
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": true,
			"msg":   err.Error(),
		})
	}

	return c.Status(fiber.StatusOK).JSON(fiber.Map{
		"error": false,
		"msg":   nil,
		"data": fiber.Map{
			"starred": true,
		},
	})
}

// UnstarVHost removes a virtual host from the starred list
// @Description Unstar a virtual host
// @Summary Unstar a virtual host
// @Tags VirtualHost
// @Accept json
// @Produce json
// @Param path body string true "Path to virtual host configuration file"
// @Success 200 {object} fiber.Map
// @Router /v1/docker/unstar_vhost [post]
func UnstarVHost(c *fiber.Ctx) error {
	type Parameter struct {
		Path string `json:"path"`
	}

	model := &Parameter{}
	if err := c.BodyParser(model); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": true,
			"msg":   err.Error(),
		})
	}

	manager := docker_manager.GetDockerManager()
	err := manager.Virtualhost.UnstarVHost(model.Path)
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": true,
			"msg":   err.Error(),
		})
	}

	return c.Status(fiber.StatusOK).JSON(fiber.Map{
		"error": false,
		"msg":   nil,
		"data": fiber.Map{
			"starred": false,
		},
	})
}

// GetPhpServices method to create a new user.
// @Description Create a new user.
// @Summary create a new user
// @Tags User
// @Accept json
// @Produce json
// @Param email body string true "Email"
// @Param password body string true "Password"
// @Param user_role body string true "User role"
// @Success 200 {object} models.User
// @Router /v1/docker/env [get]
func GetPhpServices(c *fiber.Ctx) error {

	manager := docker_manager.GetDockerManager()
	list := manager.ActiveServices()
	var services []string
	for _, service := range list {
		if strings.Contains(service, "php") {
			services = append(services, service)
		}
	}

	return c.Status(fiber.StatusOK).JSON(fiber.Map{
		"error": false,
		"msg":   nil,
		"data":  services,
	})
}

// GetDevEnv returns dev environment list from memory DB.
// @Description Get dev environment list.
// @Summary get dev env list
// @Tags Docker
// @Produce json
// @Router /v1/docker/devenv [get]
func GetDevEnv(c *fiber.Ctx) error {
	devEnvList := devenv.GetDevEnvManager().GetList()
	return c.Status(fiber.StatusOK).JSON(fiber.Map{
		"error": false,
		"msg":   nil,
		"data":  devEnvList,
	})
}

// GetVHostContent method to create a new user.
// @Description Create a new user.
// @Summary create a new user
// @Tags User
// @Accept json
// @Produce json
// @Param email body string true "Email"
// @Param password body string true "Password"
// @Param user_role body string true "User role"
// @Success 200 {object} models.User
// @Router /v1/docker/env [get]
func GetVHostContent(c *fiber.Ctx) error {

	type Parameter struct {
		Path string `json:"path"`
	}

	model := &Parameter{}
	// Checking received data from JSON body.
	if err := c.BodyParser(model); err != nil {
		// Return status 400 and error message.
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": true,
			"msg":   err.Error(),
		})
	}

	if !vhostFileAllowed(model.Path) {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": "not a virtual host file"})
	}
	file, err := os.ReadFile(model.Path)

	return c.Status(fiber.StatusOK).JSON(fiber.Map{
		"error": err != nil,
		"msg":   nil,
		"data":  string(file),
	})
}

// SetVHostContent method to create a new user.
// @Description Create a new user.
// @Summary create a new user
// @Tags User
// @Accept json
// @Produce json
// @Param email body string true "Email"
// @Param password body string true "Password"
// @Param user_role body string true "User role"
// @Success 200 {object} models.User
// @Router /v1/docker/env [get]
func SetVHostContent(c *fiber.Ctx) error {

	type Parameter struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}

	model := &Parameter{}
	// Checking received data from JSON body.
	if err := c.BodyParser(model); err != nil {
		// Return status 400 and error message.
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": true,
			"msg":   err.Error(),
		})
	}

	if !vhostFileAllowed(model.Path) {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": "not a virtual host file"})
	}
	err := os.WriteFile(model.Path, []byte(model.Content), 0644)

	return c.Status(fiber.StatusOK).JSON(fiber.Map{
		"error": err != nil,
		"msg":   nil,
		"data": fiber.Map{
			"content": model.Content,
		},
	})
}

// GetVHostEnvMode detects the current environment mode (dev/prod) from virtual host configuration.
// @Description Detect environment mode from virtual host config
// @Summary Get virtual host environment mode
// @Tags VirtualHost
// @Accept json
// @Produce json
// @Param path body string true "Path to virtual host configuration file"
// @Success 200 {object} fiber.Map
// @Router /v1/docker/vhost_env_mode [post]
func GetVHostEnvMode(c *fiber.Ctx) error {
	type Parameter struct {
		Path string `json:"path"`
	}

	model := &Parameter{}
	if err := c.BodyParser(model); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": true,
			"msg":   err.Error(),
		})
	}

	if !vhostFileAllowed(model.Path) {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": "not a virtual host file"})
	}
	content, err := os.ReadFile(model.Path)
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": true,
			"msg":   err.Error(),
		})
	}

	mode, hasEnvConfig := detectEnvMode(string(content))

	return c.Status(fiber.StatusOK).JSON(fiber.Map{
		"error": false,
		"msg":   nil,
		"data": fiber.Map{
			"mode":         mode,
			"hasEnvConfig": hasEnvConfig,
		},
	})
}

// ToggleVHostEnvMode toggles between development and production mode in virtual host configuration.
// @Description Toggle environment mode in virtual host config
// @Summary Toggle virtual host environment mode
// @Tags VirtualHost
// @Accept json
// @Produce json
// @Param path body string true "Path to virtual host configuration file"
// @Success 200 {object} fiber.Map
// @Router /v1/docker/toggle_vhost_env [post]
func ToggleVHostEnvMode(c *fiber.Ctx) error {
	type Parameter struct {
		Path string `json:"path"`
	}

	model := &Parameter{}
	if err := c.BodyParser(model); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": true,
			"msg":   err.Error(),
		})
	}

	if !vhostFileAllowed(model.Path) {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": "not a virtual host file"})
	}
	content, err := os.ReadFile(model.Path)
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": true,
			"msg":   err.Error(),
		})
	}

	newContent, newMode := toggleEnvMode(string(content))

	err = os.WriteFile(model.Path, []byte(newContent), 0644)
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": true,
			"msg":   err.Error(),
		})
	}

	// Restart nginx/httpd to apply changes
	docker_manager.GetDockerManager().RestartAll()

	return c.Status(fiber.StatusOK).JSON(fiber.Map{
		"error": false,
		"msg":   nil,
		"data": fiber.Map{
			"mode":    newMode,
			"content": newContent,
		},
	})
}

// detectEnvMode detects the current environment mode from config content.
// Returns mode ("dev", "prod", or "") and whether environment config exists.
func detectEnvMode(content string) (string, bool) {
	lines := strings.Split(content, "\n")
	hasDevActive := false
	hasProdActive := false
	hasEnvConfig := false

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		isCommented := strings.HasPrefix(trimmed, "#")
		lowerLine := strings.ToLower(trimmed)

		// Check for fastcgi_param APP_ENV, APPLICATION_ENV, or SetEnv patterns
		if strings.Contains(lowerLine, "fastcgi_param") || strings.Contains(lowerLine, "setenv") {
			if strings.Contains(lowerLine, "app_env") || strings.Contains(lowerLine, "application_env") {
				hasEnvConfig = true
				if !isCommented {
					if strings.Contains(lowerLine, "dev") || strings.Contains(lowerLine, "development") {
						hasDevActive = true
					} else if strings.Contains(lowerLine, "prod") || strings.Contains(lowerLine, "production") {
						hasProdActive = true
					}
				}
			}
		}
	}

	if hasDevActive {
		return "dev", hasEnvConfig
	}
	if hasProdActive {
		return "prod", hasEnvConfig
	}
	return "", hasEnvConfig
}

// toggleEnvMode toggles between dev and prod mode in config content.
// Returns the new content and the new mode.
func toggleEnvMode(content string) (string, string) {
	lines := strings.Split(content, "\n")
	var newLines []string

	// First pass: determine current mode
	currentMode := ""
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		isCommented := strings.HasPrefix(trimmed, "#")
		lowerLine := strings.ToLower(trimmed)

		if strings.Contains(lowerLine, "fastcgi_param") || strings.Contains(lowerLine, "setenv") {
			if strings.Contains(lowerLine, "app_env") || strings.Contains(lowerLine, "application_env") {
				if !isCommented {
					if strings.Contains(lowerLine, "dev") || strings.Contains(lowerLine, "development") {
						currentMode = "dev"
					} else if strings.Contains(lowerLine, "prod") || strings.Contains(lowerLine, "production") {
						currentMode = "prod"
					}
					break
				}
			}
		}
	}

	// Determine target mode
	targetMode := "dev"
	if currentMode == "dev" {
		targetMode = "prod"
	}

	// Second pass: apply the toggle
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		lowerLine := strings.ToLower(trimmed)

		if strings.Contains(lowerLine, "fastcgi_param") || strings.Contains(lowerLine, "setenv") {
			if strings.Contains(lowerLine, "app_env") || strings.Contains(lowerLine, "application_env") {
				isCommented := strings.HasPrefix(trimmed, "#")
				isDev := strings.Contains(lowerLine, "dev") || strings.Contains(lowerLine, "development")
				isProd := strings.Contains(lowerLine, "prod") || strings.Contains(lowerLine, "production")

				if !isCommented {
					// Currently active line - comment it out
					newLines = append(newLines, "# "+line)
				} else {
					// Commented line - check if it should be uncommented
					if (targetMode == "dev" && isDev) || (targetMode == "prod" && isProd) {
						// Find the position of # in the line and remove "# " or just "#"
						hashIdx := strings.Index(line, "#")
						if hashIdx >= 0 {
							prefix := line[:hashIdx]
							rest := line[hashIdx+1:]
							// Remove leading space after # if present
							if len(rest) > 0 && rest[0] == ' ' {
								rest = rest[1:]
							}
							newLines = append(newLines, prefix+rest)
						} else {
							newLines = append(newLines, line)
						}
					} else {
						// Keep as commented
						newLines = append(newLines, line)
					}
				}
				continue
			}
		}
		newLines = append(newLines, line)
	}

	return strings.Join(newLines, "\n"), targetMode
}

// GetVHostTerminalInfo parses virtualhost file and extracts container and domain information.
// @Description Parse virtualhost file and extract container and domain for terminal
// @Summary Get virtual host terminal info
// @Tags VirtualHost
// @Accept json
// @Produce json
// @Param path body string true "Path to virtual host configuration file"
// @Success 200 {object} fiber.Map
// @Router /v1/docker/vhost_terminal_info [post]
func GetVHostTerminalInfo(c *fiber.Ctx) error {
	type Parameter struct {
		Path string `json:"path"`
	}

	model := &Parameter{}
	if err := c.BodyParser(model); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": true,
			"msg":   err.Error(),
		})
	}

	if !vhostFileAllowed(model.Path) {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": "not a virtual host file"})
	}
	content, err := os.ReadFile(model.Path)
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": true,
			"msg":   err.Error(),
		})
	}

	container, domain := parseVHostForTerminal(string(content))

	return c.Status(fiber.StatusOK).JSON(fiber.Map{
		"error": false,
		"msg":   nil,
		"data": fiber.Map{
			"container": container,
			"domain":    domain,
		},
	})
}

// parseVHostForTerminal extracts container name and domain from virtualhost content.
// For nginx: looks for fastcgi_pass and server_name
// For apache/httpd: looks for ProxyPassMatch fcgi:// and ServerName
func parseVHostForTerminal(content string) (container string, domain string) {
	const fcgiPrefix = "fcgi://"
	lines := strings.Split(content, "\n")

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)

		// Skip comments
		if strings.HasPrefix(trimmed, "#") {
			continue
		}

		// Extract domain from server_name (nginx) or ServerName (httpd)
		if domain == "" {
			if strings.HasPrefix(trimmed, "server_name") {
				// nginx: server_name example.com;
				parts := strings.Fields(trimmed)
				if len(parts) >= 2 {
					domain = strings.TrimSuffix(parts[1], ";")
				}
			} else if strings.HasPrefix(trimmed, "ServerName") {
				// httpd: ServerName example.com
				parts := strings.Fields(trimmed)
				if len(parts) >= 2 {
					domain = parts[1]
				}
			}
		}

		// Extract container from fastcgi_pass (nginx) or ProxyPassMatch fcgi:// (httpd)
		if container == "" {
			if strings.Contains(trimmed, "fastcgi_pass") {
				// nginx: fastcgi_pass php82:9000; (extracts container name before colon)
				parts := strings.Fields(trimmed)
				for _, part := range parts {
					if colonIdx := strings.Index(part, ":"); colonIdx > 0 {
						container = strings.TrimSuffix(part[:colonIdx], ";")
						break
					}
				}
			} else if strings.Contains(trimmed, fcgiPrefix) {
				// httpd: ProxyPassMatch ^/(.*\.php(/.*)?)$ fcgi://php82:9000/var/www/html/folder/$1
				idx := strings.Index(trimmed, fcgiPrefix)
				if idx >= 0 {
					rest := trimmed[idx+len(fcgiPrefix):]
					if colonIdx := strings.Index(rest, ":"); colonIdx >= 0 {
						container = rest[:colonIdx]
					}
				}
			}
		}

		// If we found both, we can stop
		if container != "" && domain != "" {
			break
		}
	}

	return container, domain
}

// DeleteVHost method to create a new user.
// @Description Create a new user.
// @Summary create a new user
// @Tags User
// @Accept json
// @Produce json
// @Param email body string true "Email"
// @Param password body string true "Password"
// @Param user_role body string true "User role"
// @Success 200 {object} models.User
// @Router /v1/docker/env [get]
func DeleteVHost(c *fiber.Ctx) error {

	type Parameter struct {
		Path string `json:"path"`
	}

	model := &Parameter{}
	// Checking received data from JSON body.
	if err := c.BodyParser(model); err != nil {
		// Return status 400 and error message.
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": true,
			"msg":   err.Error(),
		})
	}

	if !vhostFileAllowed(model.Path) {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": "not a virtual host file"})
	}
	err := os.Remove(model.Path)

	return c.Status(fiber.StatusOK).JSON(fiber.Map{
		"error": err != nil,
		"msg":   nil,
		"data":  fiber.Map{},
	})
}

// CreateVHost method to create a new user.
// @Description Create a new user.
// @Summary create a new user
// @Tags User
// @Accept json
// @Produce json
// @Param email body string true "Email"
// @Param password body string true "Password"
// @Param user_role body string true "User role"
// @Success 200 {object} models.User
// @Router /v1/docker/env [get]
// flexString accepts either a JSON string or a JSON number and stores it as a string.
type flexString string

func (f *flexString) UnmarshalJSON(b []byte) error {
	if bytes.Equal(b, []byte("null")) {
		*f = ""
		return nil
	}
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		*f = flexString(s)
		return nil
	}
	var n json.Number
	if err := json.Unmarshal(b, &n); err != nil {
		return err
	}
	*f = flexString(n.String())
	return nil
}

func CreateVHost(c *fiber.Ctx) error {

	type Parameter struct {
		Domain            string `json:"domain"`
		Service           string `json:"service"`
		ConfigurationType string `json:"configurationType"`
		ProxyPass         flexString `json:"proxyPass"` // form sends a number input
		Folder            string `json:"folder"`
		PhpService        string `json:"phpService"`
	}

	model := &Parameter{}
	// Checking received data from JSON body.
	if err := c.BodyParser(model); err != nil {
		// Return status 400 and error message.
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": true,
			"msg":   err.Error(),
		})
	}

	if model.ConfigurationType == "Default" {
		model.ProxyPass = ""
	} else {
		model.Folder = ""
		model.PhpService = ""
	}

	manager := docker_manager.GetDockerManager()

	if err := manager.AddVirtualHost(model.Service, model.Domain, model.Folder, model.PhpService, model.ConfigurationType, string(model.ProxyPass), true); err != nil {
		status := fiber.StatusBadRequest
		if errors.Is(err, docker_manager.ErrVirtualHostExists) {
			status = fiber.StatusConflict
		}
		return c.Status(status).JSON(fiber.Map{
			"error": true,
			"msg":   err.Error(),
		})
	}

	return c.Status(fiber.StatusOK).JSON(fiber.Map{
		"error": false,
		"msg":   nil,
		"data":  fiber.Map{},
	})
}

// CreateDevEnv method to create a new user.
// @Description Create a new user.
// @Summary create a new user
// @Tags User
// @Accept json
// @Produce json
// @Param email body string true "Email"
// @Param password body string true "Password"
// @Param user_role body string true "User role"
// @Success 200 {object} models.User
// @Router /v1/docker/env [get]
func CreateDevEnv(c *fiber.Ctx) error {

	model := &devenv.DevEnvModel{}
	// Checking received data from JSON body.
	if err := c.BodyParser(model); err != nil {
		// Return status 400 and error message.
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": true,
			"msg":   err.Error(),
		})
	}

	result := devenv.GetDevEnvManager().AddDevEnv(model)

	if !result {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": true,
			"msg":   "User already exists or port/redockPort is already in use",
		})
	}

	return c.Status(fiber.StatusOK).JSON(fiber.Map{
		"error": false,
		"msg":   nil,
		"data":  fiber.Map{},
	})
}

// EditDevEnv method to create a new user.
// @Description Create a new user.
// @Summary create a new user
// @Tags User
// @Accept json
// @Produce json
// @Param email body string true "Email"
// @Param password body string true "Password"
// @Param user_role body string true "User role"
// @Success 200 {object} models.User
// @Router /v1/docker/env [get]
func EditDevEnv(c *fiber.Ctx) error {

	model := &devenv.DevEnvModel{}
	// Checking received data from JSON body.
	if err := c.BodyParser(model); err != nil {
		// Return status 400 and error message.
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": true,
			"msg":   err.Error(),
		})
	}

	result := devenv.GetDevEnvManager().EditDevEnv(model)

	if !result {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": true,
			"msg":   "User not found or port/redockPort is already in use",
		})
	}

	return c.Status(fiber.StatusOK).JSON(fiber.Map{
		"error": false,
		"msg":   nil,
		"data":  fiber.Map{},
	})
}

// DeleteDevEnv method to create a new user.
// @Description Create a new user.
// @Summary create a new user
// @Tags User
// @Accept json
// @Produce json
// @Param email body string true "Email"
// @Param password body string true "Password"
// @Param user_role body string true "User role"
// @Success 200 {object} models.User
// @Router /v1/docker/env [get]
func DeleteDevEnv(c *fiber.Ctx) error {

	model := &devenv.DevEnvModel{}
	// Checking received data from JSON body.
	if err := c.BodyParser(model); err != nil {
		// Return status 400 and error message.
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": true,
			"msg":   err.Error(),
		})
	}

	devenv.GetDevEnvManager().DeleteDevEnv(model.Username)

	return c.Status(fiber.StatusOK).JSON(fiber.Map{
		"error": false,
		"msg":   nil,
		"data":  fiber.Map{},
	})
}

// RegenerateDevEnv method to create a new user.
// @Description Create a new user.
// @Summary create a new user
// @Tags User
// @Accept json
// @Produce json
// @Param email body string true "Email"
// @Param password body string true "Password"
// @Param user_role body string true "User role"
// @Success 200 {object} models.User
// @Router /v1/docker/env [get]
func RegenerateDevEnv(c *fiber.Ctx) error {
	devenv.GetDevEnvManager().Regenerate()

	return c.Status(fiber.StatusOK).JSON(fiber.Map{
		"error": false,
		"msg":   nil,
		"data":  fiber.Map{},
	})
}

// RegenerateDevEnv method to create a new user.
// @Description Create a new user.
// @Summary create a new user
// @Tags User
// @Accept json
// @Produce json
// @Param email body string true "Email"
// @Param password body string true "Password"
// @Param user_role body string true "User role"
// @Success 200 {object} models.User
// @Router /v1/docker/install [get]
func Install(c *fiber.Ctx) error {
	devenv.GetDevEnvManager().Install()

	return c.Status(fiber.StatusOK).JSON(fiber.Map{
		"error": false,
		"msg":   nil,
		"data":  fiber.Map{},
	})
}

// AddXDebug method to create a new user.
// @Description Create a new user.
// @Summary create a new user
// @Tags User
// @Accept json
// @Produce json
// @Param email body string true "Email"
// @Param password body string true "Password"
// @Param user_role body string true "User role"
// @Success 200 {object} models.User
// @Router /v1/docker/env [get]
func AddXDebug(c *fiber.Ctx) error {
	docker_manager.GetDockerManager().AddXDebug()

	return c.Status(fiber.StatusOK).JSON(fiber.Map{
		"error": false,
		"msg":   nil,
		"data":  fiber.Map{},
	})
}

// RemoveXDebug method to create a new user.
// @Description Create a new user.
// @Summary create a new user
// @Tags User
// @Accept json
// @Produce json
// @Param email body string true "Email"
// @Param password body string true "Password"
// @Param user_role body string true "User role"
// @Success 200 {object} models.User
// @Router /v1/docker/env [get]
func RemoveXDebug(c *fiber.Ctx) error {
	docker_manager.GetDockerManager().RemoveXDebug()

	return c.Status(fiber.StatusOK).JSON(fiber.Map{
		"error": false,
		"msg":   nil,
		"data":  fiber.Map{},
	})
}

// RestartNginxHttpd method to create a new user.
// @Description Create a new user.
// @Summary create a new user
// @Tags User
// @Accept json
// @Produce json
// @Param email body string true "Email"
// @Param password body string true "Password"
// @Param user_role body string true "User role"
// @Success 200 {object} models.User
// @Router /v1/docker/env [get]
func RestartNginxHttpd(c *fiber.Ctx) error {
	docker_manager.GetDockerManager().RestartAll()

	return c.Status(fiber.StatusOK).JSON(fiber.Map{
		"error": false,
		"msg":   nil,
		"data":  fiber.Map{},
	})
}

// SelfUpdate method to create a new user.
// @Description Create a new user.
// @Summary create a new user
// @Tags User
// @Accept json
// @Produce json
// @Param email body string true "Email"
// @Param password body string true "Password"
// @Param user_role body string true "User role"
// @Success 200 {object} models.User
// @Router /v1/docker/env [get]
func SelfUpdate(c *fiber.Ctx) error {

	log.Println("https://github.com/onuragtas/redock/releases/latest/download/redock_"+runtime.GOOS+"_"+runtime.GOARCH, "downloading...")

	var updater = &selfupdate.Updater{
		CurrentVersion: "v1.0.0",
		BinURL:         "https://github.com/onuragtas/redock/releases/latest/download/redock_" + runtime.GOOS + "_" + runtime.GOARCH,
		Dir:            "update/",
		CmdName:        "/docker-env",
	}

	if updater != nil {
		log.Println("update: started, please wait...")
		err := updater.Update()
		if err != nil {
			log.Println("update error:", err)
		}
		path, _ := osext.Executable()
		log.Println("update: finished")
		if err := syscall.Exec(path, os.Args, os.Environ()); err != nil {
			panic(err)
		}
	}

	return c.Status(fiber.StatusOK).JSON(fiber.Map{
		"error": false,
		"msg":   nil,
		"data":  fiber.Map{},
	})
}

// UpdateDocker method to create a new user.
// @Description Create a new user.
// @Summary create a new user
// @Tags User
// @Accept json
// @Produce json
// @Param email body string true "Email"
// @Param password body string true "Password"
// @Param user_role body string true "User role"
// @Success 200 {object} models.User
// @Router /v1/docker/env [get]
func UpdateDocker(c *fiber.Ctx) error {
	// Re-sync the repository system (replaces the old git clone/pull).
	if m, err := stacksManager(); err == nil {
		m.Sync()
	}
	return c.Status(fiber.StatusOK).JSON(fiber.Map{
		"error": false,
		"msg":   nil,
		"data":  fiber.Map{},
	})
}

// UpdateDockerImages method to create a new user.
// @Description Create a new user.
// @Summary create a new user
// @Tags User
// @Accept json
// @Produce json
// @Param email body string true "Email"
// @Param password body string true "Password"
// @Param user_role body string true "User role"
// @Success 200 {object} models.User
// @Router /v1/docker/env [get]
func UpdateDockerImages(c *fiber.Ctx) error {
	// Pull only the active (user-started) image-based services via the SDK.
	if m, err := stacksManager(); err == nil {
		active := map[string]bool{}
		for _, name := range m.Active() {
			active[name] = true
		}
		specs, _ := m.Catalog()
		for _, s := range specs {
			if s.Image != "" && active[s.Name] {
				log.Println("docker pull", s.Image)
				_ = m.Engine.PullImage(context.Background(), s.Image, s.Platform, os.Stdout)
			}
		}
	}

	return c.Status(fiber.StatusOK).JSON(fiber.Map{
		"error": false,
		"msg":   nil,
		"data":  fiber.Map{},
	})
}

// AddService method to create a new user.
// @Description Create a new user.
// @Summary create a new user
// @Tags User
// @Accept json
// @Produce json
// @Param email body string true "Email"
// @Param password body string true "Password"
// @Param user_role body string true "User role"
// @Success 200 {object} models.User
// @Router /v1/docker/env [get]
func AddService(c *fiber.Ctx) error {

	type Parameter struct {
		Service string `json:"service"`
	}

	model := &Parameter{}
	// Checking received data from JSON body.
	if err := c.BodyParser(model); err != nil {
		// Return status 400 and error message.
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": true,
			"msg":   err.Error(),
		})
	}

	docker_manager.GetDockerManager().AddService(model.Service)

	return c.Status(fiber.StatusOK).JSON(fiber.Map{
		"error": false,
		"msg":   nil,
		"data":  fiber.Map{},
	})
}

// RemoveService method to create a new user.
// @Description Create a new user.
// @Summary create a new user
// @Tags User
// @Accept json
// @Produce json
// @Param email body string true "Email"
// @Param password body string true "Password"
// @Param user_role body string true "User role"
// @Success 200 {object} models.User
// @Router /v1/docker/env [get]
func RemoveService(c *fiber.Ctx) error {

	type Parameter struct {
		Service string `json:"service"`
	}

	model := &Parameter{}
	// Checking received data from JSON body.
	if err := c.BodyParser(model); err != nil {
		// Return status 400 and error message.
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": true,
			"msg":   err.Error(),
		})
	}

	docker_manager.GetDockerManager().RemoveService(model.Service)

	return c.Status(fiber.StatusOK).JSON(fiber.Map{
		"error": false,
		"msg":   nil,
		"data":  fiber.Map{},
	})
}

// vhostFileAllowed reports whether path is one of the virtual host config
// files the panel lists (under the nginx and httpd config directories). The
// vhost endpoints read, write and delete the path they are given as root, so
// anything else — /etc/cron.d, the panel's own data files — is refused.
func vhostFileAllowed(path string) bool {
	if path == "" {
		return false
	}
	want := filepath.Clean(path)
	manager := docker_manager.GetDockerManager()
	if manager == nil || manager.Virtualhost == nil {
		return false
	}
	for _, f := range manager.Virtualhost.VirtualHosts() {
		if filepath.Clean(f) == want {
			return true
		}
	}
	return false
}
