package controllers

import (
	"encoding/json"
	"io"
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

	"github.com/gofiber/fiber/v2"
)

func setupSignIn(t *testing.T) *fiber.App {
	t.Helper()
	db, err := memory.NewDatabase(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := memory.Register[*models.User](db, "users"); err != nil {
		t.Fatal(err)
	}
	jwtsecrets.Ensure(nil)
	database.SetGlobalDB(db)
	admin := &models.User{Email: "admin@test", UserRole: repository.AdminRoleName, UserStatus: 1,
		PasswordHash: utils.GeneratePassword("right-password")}
	if err := memory.Create[*models.User](db, "users", admin); err != nil {
		t.Fatal(err)
	}
	signInFailsPerIP.Reset()
	signInFailsPerEmail.Reset()
	app := fiber.New()
	app.Post("/sign/in", UserSignIn)
	return app
}

func signIn(t *testing.T, app *fiber.App, email, pass string) (int, string) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"email": email, "password": pass})
	req := httptest.NewRequest(http.MethodPost, "/sign/in", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	res, err := app.Test(req, -1)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

// An unknown address and a wrong password must look the same.
func TestSignInDoesNotRevealAddresses(t *testing.T) {
	app := setupSignIn(t)
	s1, b1 := signIn(t, app, "nobody@test", "whatever-password")
	s2, b2 := signIn(t, app, "admin@test", "wrong-password")
	if s1 != s2 || b1 != b2 {
		t.Fatalf("unknown address: %d %s\nwrong password: %d %s", s1, b1, s2, b2)
	}
	if s1 != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", s1)
	}
	if s, _ := signIn(t, app, "admin@test", "right-password"); s != http.StatusOK {
		t.Fatalf("right password: status %d", s)
	}
}

// After too many failures from one IP even the right password is refused for
// a while; successful sign-ins do not count.
func TestSignInFailuresAreLimited(t *testing.T) {
	app := setupSignIn(t)
	for i := 0; i < 3; i++ {
		if s, _ := signIn(t, app, "admin@test", "right-password"); s != http.StatusOK {
			t.Fatalf("sign-in %d: %d", i, s)
		}
	}
	for i := 0; i < 10; i++ {
		if s, _ := signIn(t, app, "admin@test", "wrong-password"); s != http.StatusUnauthorized {
			t.Fatalf("failure %d: status %d, want 401", i, s)
		}
	}
	if s, _ := signIn(t, app, "admin@test", "right-password"); s != http.StatusTooManyRequests {
		t.Fatalf("after 10 failures: status %d, want 429", s)
	}
}
