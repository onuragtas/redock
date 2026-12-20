package routes

import (
	"net/http"
	"path/filepath"
	"testing"

	"redock/app/models"
	"redock/pkg/repository"
	"redock/pkg/utils"
	"redock/platform/database"
	"redock/platform/jwtsecrets"
	"redock/platform/memory"

	"github.com/gofiber/fiber/v2"
)

type hostFixture struct {
	app                       *fiber.App
	adminTok, userTok, offTok string
	db                        *memory.Database
}

func setupHostRoutes(t *testing.T) hostFixture {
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
	jwtsecrets.Ensure(nil)
	database.SetGlobalDB(db)

	admin := &models.User{Email: "admin@test", UserRole: repository.AdminRoleName, UserStatus: 1}
	user := &models.User{Email: "user@test", UserRole: repository.UserRoleName, UserStatus: 1}
	off := &models.User{Email: "off@test", UserRole: repository.UserRoleName, UserStatus: 0}
	for _, u := range []*models.User{admin, user, off} {
		must(memory.Create[*models.User](db, "users", u))
	}
	tok := func(id uint) string {
		tk, err := utils.GenerateNewTokens(int(id), 0, nil)
		must(err)
		return tk.Access
	}

	app := fiber.New()
	PrivateRoutes(app)
	LocalProxyRoutes(app)
	PHPXDebugAdapterRoutes(app)
	return hostFixture{app: app, adminTok: tok(admin.ID), userTok: tok(user.ID), offTok: tok(off.ID), db: db}
}

// Everything that touches the host as root — files, containers, images,
// self-update, listeners that forward anywhere — is for admins only. A
// non-admin panel account used to reach all of it.
func TestHostEndpointsAreAdminOnly(t *testing.T) {
	f := setupHostRoutes(t)
	endpoints := []struct{ method, path, body string }{
		{http.MethodPost, "/api/v1/docker/get_vhost", `{"path":"/etc/shadow"}`},
		{http.MethodPost, "/api/v1/docker/set_vhost", `{"path":"/etc/cron.d/x","content":"x"}`},
		{http.MethodPost, "/api/v1/docker/delete_vhost", `{"path":"/etc/passwd"}`},
		{http.MethodPost, "/api/v1/docker/vhost_env_mode", `{"path":"/etc/passwd"}`},
		{http.MethodPost, "/api/v1/docker/toggle_vhost_env", `{"path":"/etc/passwd"}`},
		{http.MethodPost, "/api/v1/docker/vhost_terminal_info", `{"path":"/etc/passwd"}`},
		{http.MethodPost, "/api/v1/docker/create_vhost", `{}`},
		{http.MethodPost, "/api/v1/docker/create_devenv", `{}`},
		{http.MethodPost, "/api/v1/docker/delete_devenv", `{}`},
		{http.MethodGet, "/api/v1/docker/install", ""},
		{http.MethodGet, "/api/v1/docker/self_update", ""},
		{http.MethodGet, "/api/v1/docker/update_docker", ""},
		{http.MethodPost, "/api/v1/docker/add_service", `{}`},
		{http.MethodPost, "/api/v1/docker/service_settings", `{}`},
		{http.MethodPost, "/api/v1/stacks/up", `{}`},
		{http.MethodPost, "/api/v1/stacks/down", `{}`},
		{http.MethodPost, "/api/v1/stacks/env", `{}`},
		{http.MethodPost, "/api/v1/stacks/repositories/sync", `{}`},
		{http.MethodPost, "/api/v1/local_proxy/create", `{}`},
		{http.MethodGet, "/api/v1/local_proxy/start_all", ""},
		{http.MethodPost, "/api/v1/php_xdebug_adapter/add", `{}`},
		{http.MethodPost, "/api/v1/php_xdebug_adapter/update", `{}`},
	}
	for _, e := range endpoints {
		if got := doReq(t, f.app, e.method, e.path, f.userTok, e.body); got != http.StatusForbidden {
			t.Errorf("%s %s as non-admin = %d, want 403", e.method, e.path, got)
		}
		if got := doReq(t, f.app, e.method, e.path, "", e.body); got != http.StatusUnauthorized && got != http.StatusBadRequest {
			t.Errorf("%s %s anonymous = %d, want 400/401", e.method, e.path, got)
		}
	}
}

// Even an admin can only touch the vhost config files the panel lists.
func TestVHostFileEndpointsRefuseOtherPaths(t *testing.T) {
	f := setupHostRoutes(t)
	for _, p := range []string{"get_vhost", "set_vhost", "delete_vhost", "vhost_env_mode", "toggle_vhost_env", "vhost_terminal_info"} {
		got := doReq(t, f.app, http.MethodPost, "/api/v1/docker/"+p, f.adminTok, `{"path":"/etc/cron.d/x","content":"x"}`)
		if got != http.StatusBadRequest {
			t.Errorf("%s with /etc/cron.d/x as admin = %d, want 400", p, got)
		}
	}
}

// A switched-off account loses access straight away, admin or not.
func TestDisabledUserIsLockedOut(t *testing.T) {
	f := setupHostRoutes(t)
	if got := doReq(t, f.app, http.MethodGet, "/api/v1/auth/me", f.offTok, ""); got != http.StatusUnauthorized {
		t.Errorf("disabled user /auth/me = %d, want 401", got)
	}
	if got := doReq(t, f.app, http.MethodGet, "/api/v1/auth/me", f.userTok, ""); got != http.StatusOK {
		t.Errorf("active user /auth/me = %d, want 200", got)
	}
}

// The last admin cannot be deleted or demoted, and /menus no longer turns
// the remaining user into an admin.
func TestLastAdminIsKept(t *testing.T) {
	f := setupHostRoutes(t)
	if got := doReq(t, f.app, http.MethodDelete, "/api/v1/users/1", f.adminTok, ""); got != http.StatusConflict {
		t.Errorf("delete last admin = %d, want 409", got)
	}
	if got := doReq(t, f.app, http.MethodPut, "/api/v1/users/1", f.adminTok, `{"user_role":"user"}`); got != http.StatusConflict {
		t.Errorf("demote last admin = %d, want 409", got)
	}

	// Leave a single non-admin: /menus must not promote it.
	_ = memory.Delete[*models.User](f.db, "users", 1)
	_ = memory.Delete[*models.User](f.db, "users", 3)
	doReq(t, f.app, http.MethodGet, "/api/v1/menus", f.userTok, "")
	u, err := memory.FindByID[*models.User](f.db, "users", 2)
	if err != nil || u == nil {
		t.Fatal("user 2 missing")
	}
	if u.UserRole == repository.AdminRoleName {
		t.Error("/menus promoted the remaining non-admin to admin")
	}
}
