package middleware_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"redock/app/controllers"
	"redock/app/models"
	"redock/pkg/middleware"
	"redock/pkg/utils"
	"redock/platform/database"
	"redock/platform/memory"
)

// After sign-out, the access and refresh tokens of that session (and every
// other session of the user) no longer work; a fresh sign-in does.
func TestSignOutEndsSessions(t *testing.T) {
	f := setup(t)
	f.app.Post("/api/v1/user/sign/out", middleware.JWTProtected(), controllers.UserSignOut)
	f.app.Post("/api/v1/token/renew", controllers.RenewTokens)

	old, err := utils.GenerateNewTokens(int(f.admin), 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := status(t, f.app, "/api/v1/system/info", old.Access, false); got != http.StatusOK {
		t.Fatalf("before sign-out: %d", got)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/user/sign/out", nil)
	req.Header.Set("Authorization", "Bearer "+old.Access)
	res, err := f.app.Test(req)
	if err != nil || res.StatusCode != http.StatusNoContent {
		t.Fatalf("sign-out: %v %v", res.StatusCode, err)
	}

	for _, p := range []string{"/api/v1/auth/me", "/api/v1/system/info"} {
		if got := status(t, f.app, p, old.Access, false); got != http.StatusUnauthorized && got != http.StatusForbidden {
			t.Errorf("%s with signed-out token: %d", p, got)
		}
	}
	if got := status(t, f.app, "/ws/1", old.Access, true); got == http.StatusOK {
		t.Error("/ws accepted a signed-out token")
	}

	renew := httptest.NewRequest(http.MethodPost, "/api/v1/token/renew",
		stringsReader(`{"refresh_token":"`+old.Refresh+`"}`))
	renew.Header.Set("Content-Type", "application/json")
	res, err = f.app.Test(renew)
	if err != nil || res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("renew with signed-out refresh token: %v %v", res.StatusCode, err)
	}

	u, _ := memory.FindByID[*models.User](database.GetMemoryDB(), "users", f.admin)
	fresh, _ := utils.GenerateNewTokens(int(f.admin), u.TokenVersion, nil)
	if got := status(t, f.app, "/api/v1/system/info", fresh.Access, false); got != http.StatusOK {
		t.Fatalf("new session after sign-out: %d", got)
	}
}

func stringsReader(s string) *strings.Reader { return strings.NewReader(s) }
