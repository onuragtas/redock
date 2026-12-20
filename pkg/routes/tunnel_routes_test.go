package routes

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"redock/app/models"
	"redock/pkg/repository"
	"redock/pkg/utils"
	"redock/platform/database"
	"redock/platform/jwtsecrets"
	"redock/platform/memory"
	"redock/tunnel_server"

	"github.com/gofiber/fiber/v2"
)

type tunnelFixture struct {
	app                          *fiber.App
	adminTok, userTok, tunnelTok string
	agentTok                     string
}

func setupTunnelRoutes(t *testing.T) tunnelFixture {
	t.Helper()
	db, err := memory.NewDatabase(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	must(memory.Register[*models.User](db, "users"))
	must(memory.Register[*tunnel_server.TunnelServerConfig](db, tunnel_server.TableTunnelServerConfig))
	must(memory.Register[*tunnel_server.TunnelUser](db, tunnel_server.TableTunnelUsers))
	must(memory.Register[*tunnel_server.TunnelDomain](db, tunnel_server.TableTunnelDomains))
	must(memory.Register[*tunnel_server.TunnelAgent](db, tunnel_server.TableTunnelAgents))
	must(memory.Register[*tunnel_server.TunnelAgentAssignment](db, tunnel_server.TableTunnelAgentAssignments))
	must(memory.Register[*tunnel_server.TunnelAgentLocal](db, tunnel_server.TableTunnelAgentLocal))
	jwtsecrets.Ensure(nil)
	database.SetGlobalDB(db)
	tunnel_server.ResetLimitsForTest()

	admin := &models.User{Email: "admin@test", UserRole: repository.AdminRoleName, UserStatus: 1}
	user := &models.User{Email: "user@test", UserRole: repository.UserRoleName, UserStatus: 1}
	must(memory.Create[*models.User](db, "users", admin))
	must(memory.Create[*models.User](db, "users", user))
	panelTok := func(id uint) string {
		tok, err := utils.GenerateNewTokens(int(id), 0, nil)
		must(err)
		return tok.Access
	}

	tu := &tunnel_server.TunnelUser{Email: "tunnel@test", Status: tunnel_server.TunnelUserActive}
	must(memory.Create[*tunnel_server.TunnelUser](db, tunnel_server.TableTunnelUsers, tu))
	tunnelTok, err := tunnel_server.GenerateUserToken(tu)
	must(err)

	code, _, err := tunnel_server.CreateAgentEnrollment("dev")
	must(err)
	agent, _, err := tunnel_server.EnrollAgent(code, "c", "h", "u", "v")
	must(err)
	agentTok, err := tunnel_server.GenerateAgentToken(agent)
	must(err)

	app := fiber.New()
	PublicRoutes(app)
	TunnelServerRoutes(app)
	TunnelClientRoutes(app)
	TunnelApiRoutes(app)
	return tunnelFixture{app: app, adminTok: panelTok(admin.ID), userTok: panelTok(user.ID), tunnelTok: tunnelTok, agentTok: agentTok}
}

func doReq(t *testing.T, app *fiber.App, method, path, token, body string) int {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := app.Test(req, -1)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer res.Body.Close()
	return res.StatusCode
}

// Server administration (users, agents, assignments) is for the panel admin
// only: a tunnel token, an agent token or a non-admin panel user gets nothing.
func TestTunnelAdminEndpointsAreAdminOnly(t *testing.T) {
	f := setupTunnelRoutes(t)
	endpoints := []struct{ method, path, body string }{
		{http.MethodGet, "/api/v1/tunnel/server/config", ""},
		{http.MethodGet, "/api/v1/tunnel/server/users", ""},
		{http.MethodPost, "/api/v1/tunnel/server/users/1/approve", ""},
		{http.MethodPost, "/api/v1/tunnel/server/users/1/disable", ""},
		{http.MethodDelete, "/api/v1/tunnel/server/users/1", ""},
		{http.MethodPost, "/api/v1/tunnel/agents/enrollments", `{"label":"x"}`},
		{http.MethodGet, "/api/v1/tunnel/agents/", ""},
		{http.MethodDelete, "/api/v1/tunnel/agents/1", ""},
		{http.MethodGet, "/api/v1/tunnel/agents/1/assignments", ""},
		{http.MethodPost, "/api/v1/tunnel/agents/1/assignments", `{"local_tcp_ip":"10.0.0.5","local_tcp_port":5432}`},
		{http.MethodPut, "/api/v1/tunnel/agents/1/assignments/1", `{}`},
		{http.MethodDelete, "/api/v1/tunnel/agents/1/assignments/1", ""},
		{http.MethodGet, "/api/v1/tunnel/client/agent", ""},
		{http.MethodPost, "/api/v1/tunnel/client/agent/enroll", `{}`},
	}
	for _, e := range endpoints {
		for name, tok := range map[string]string{"anonymous": "", "tunnel user": f.tunnelTok, "agent": f.agentTok, "panel non-admin": f.userTok} {
			got := doReq(t, f.app, e.method, e.path, tok, e.body)
			if got != http.StatusUnauthorized && got != http.StatusForbidden && got != http.StatusBadRequest {
				t.Errorf("%s %s as %s = %d, want 400/401/403", e.method, e.path, name, got)
			}
		}
	}
	// And the admin does get through (the listing endpoints answer 200).
	for _, p := range []string{"/api/v1/tunnel/server/users", "/api/v1/tunnel/agents/", "/api/v1/tunnel/client/agent"} {
		if got := doReq(t, f.app, http.MethodGet, p, f.adminTok, ""); got != http.StatusOK {
			t.Errorf("GET %s as admin = %d, want 200", p, got)
		}
	}
}

// Nothing may make the server open a tunnel itself, and the keyless agent
// registration is gone.
func TestRemovedTunnelEndpointsAreGone(t *testing.T) {
	f := setupTunnelRoutes(t)
	for _, e := range []struct{ method, path string }{
		{http.MethodPost, "/api/v1/tunnel/start"},
		{http.MethodPost, "/api/v1/tunnel/stop"},
		{http.MethodGet, "/api/v1/tunnel/client-configs"},
		{http.MethodPost, "/api/v1/tunnel/auto-start"},
		{http.MethodPost, "/api/v1/tunnel/agent/register"},
	} {
		// A path under a guarded group prefix (/tunnel/client-configs sits under
		// /tunnel/client) is stopped by that group's auth first; either way
		// nothing answers it, and even the admin gets a 404.
		for _, tok := range []string{"", f.tunnelTok, f.adminTok} {
			got := doReq(t, f.app, e.method, e.path, tok, `{"Domain":"x","LocalTcpIp":"10.0.0.5","LocalTcpPort":5432}`)
			if got != http.StatusNotFound && got != http.StatusMethodNotAllowed && got != http.StatusUnauthorized {
				t.Errorf("%s %s = %d, want 404 (or 401 from a group guard)", e.method, e.path, got)
			}
		}
		if got := doReq(t, f.app, e.method, e.path, f.adminTok, `{}`); got != http.StatusNotFound && got != http.StatusMethodNotAllowed {
			t.Errorf("%s %s as admin = %d, want 404", e.method, e.path, got)
		}
	}
}

// Agent tokens are for the daemon only; the domain API refuses them, and a
// non-admin panel user is not treated as admin there either.
func TestDomainAPIAuth(t *testing.T) {
	f := setupTunnelRoutes(t)
	for name, tok := range map[string]string{"anonymous": "", "agent": f.agentTok, "panel non-admin": f.userTok} {
		if got := doReq(t, f.app, http.MethodGet, "/api/v1/tunnel/domains", tok, ""); got != http.StatusUnauthorized {
			t.Errorf("GET /tunnel/domains as %s = %d, want 401", name, got)
		}
	}
	if got := doReq(t, f.app, http.MethodGet, "/api/v1/tunnel/domains", f.tunnelTok, ""); got != http.StatusOK {
		t.Errorf("GET /tunnel/domains as tunnel user = %d, want 200", got)
	}
	// The admin cannot create an ownerless domain.
	if got := doReq(t, f.app, http.MethodPost, "/api/v1/tunnel/domains", f.adminTok, `{}`); got != http.StatusForbidden {
		t.Errorf("POST /tunnel/domains as admin = %d, want 403", got)
	}
}

// Agent endpoints need the agent's id and secret.
func TestAgentEndpointsNeedSecret(t *testing.T) {
	f := setupTunnelRoutes(t)
	for _, tok := range []string{"", f.tunnelTok, f.adminTok, f.agentTok} {
		if got := doReq(t, f.app, http.MethodPost, "/api/v1/tunnel/agent/token", tok, `{}`); got != http.StatusUnauthorized {
			t.Errorf("POST /tunnel/agent/token without secret = %d, want 401", got)
		}
		if got := doReq(t, f.app, http.MethodGet, "/api/v1/tunnel/agent/assignments", tok, ""); got != http.StatusUnauthorized {
			t.Errorf("GET /tunnel/agent/assignments without secret = %d, want 401", got)
		}
	}
	if got := doReq(t, f.app, http.MethodPost, "/api/v1/tunnel/agent/enroll", "", `{"code":"NOPE"}`); got != http.StatusUnauthorized {
		t.Errorf("enroll with a bad code = %d, want 401", got)
	}
}
