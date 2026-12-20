package controllers

import (
	"strings"
	"sync"
	"time"

	"redock/app/models"
	"redock/pkg/middleware"
	"redock/pkg/ratelimit"
	"redock/pkg/repository"
	"redock/pkg/utils"
	"redock/platform/database"
	"redock/platform/memory"

	"github.com/gofiber/fiber/v2"
)

// UserSignUp method to create the first user only (always admin). Sonraki kullanıcılar sadece admin panelinden eklenir.
// @Description Create the first user (admin). Further users must be added by an admin.
// @Summary create first user (admin)
// @Tags User
// @Accept json
// @Produce json
// @Param email body string true "Email"
// @Param password body string true "Password"
// @Success 200 {object} models.User
// @Router /v1/user/sign/up [post]
func UserSignUp(c *fiber.Ctx) error {
	signUp := &models.SignUp{}

	if err := c.BodyParser(signUp); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": true,
			"msg":   err.Error(),
		})
	}

	validate := utils.NewValidator()
	if err := validate.Struct(signUp); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": true,
			"msg":   utils.ValidatorErrors(err),
		})
	}

	db := database.GetMemoryDB()
	if db == nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": true,
			"msg":   "database not initialized",
		})
	}

	existing := memory.FindAll[*models.User](db, "users")
	if len(existing) > 0 {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": true,
			"msg":   "New user can only be added by an existing admin",
		})
	}

	user := &models.User{}
	user.Email = signUp.Email
	user.PasswordHash = utils.GeneratePassword(signUp.Password)
	if user.PasswordHash == "" { // over bcrypt's 72 bytes (non-ASCII can pass max=72)
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": "password is too long"})
	}
	user.UserStatus = 1
	user.UserRole = repository.AdminRoleName // İlk kullanıcı her zaman admin

	if err := validate.Struct(user); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": true,
			"msg":   utils.ValidatorErrors(err),
		})
	}

	if err := memory.Create(db, "users", user); err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": true,
			"msg":   err.Error(),
		})
	}

	responseUser := *user
	responseUser.PasswordHash = ""

	return c.JSON(fiber.Map{
		"error": false,
		"msg":   nil,
		"user":  responseUser,
	})
}

// UserSignIn method to auth user and return access and refresh tokens.
// @Description Auth user and return access and refresh token.
// @Summary auth user and return access and refresh token
// @Tags User
// @Accept json
// @Produce json
// @Param email body string true "User Email"
// @Param password body string true "User Password"
// @Success 200 {string} status "ok"
// @Router /v1/user/sign/in [post]
func UserSignIn(c *fiber.Ctx) error {
	// Create a new user auth struct.
	signIn := &models.SignIn{}

	// Checking received data from JSON body.
	if err := c.BodyParser(signIn); err != nil {
		// Return status 400 and error message.
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": true,
			"msg":   err.Error(),
		})
	}

	db := database.GetMemoryDB()
	if db == nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": true,
			"msg":   "database not initialized",
		})
	}

	// Failed attempts are limited per client IP and per e-mail address; the
	// e-mail limit is looser so an attacker cannot easily lock the admin out.
	ip := middleware.ClientIP(c)
	emailKey := strings.ToLower(strings.TrimSpace(signIn.Email))
	if signInFailsPerIP.Exceeded(ip) || signInFailsPerEmail.Exceeded(emailKey) {
		return c.Status(fiber.StatusTooManyRequests).JSON(fiber.Map{
			"error": true,
			"msg":   "too many failed sign-in attempts, try again later",
		})
	}

	// Unknown address and wrong password get the same
	// answer, and an unknown address still costs a bcrypt compare, so the
	// response does not tell which addresses exist.
	var foundedUser models.User
	ok := false
	if users := memory.Where[*models.User](db, "users", "Email", signIn.Email); len(users) > 0 {
		foundedUser = *users[0]
		ok = utils.ComparePasswords(foundedUser.PasswordHash, signIn.Password)
	} else {
		utils.ComparePasswords(dummyPasswordHash(), signIn.Password)
	}
	if !ok {
		signInFailsPerIP.Allow(ip)
		signInFailsPerEmail.Allow(emailKey)
		return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{
			"error": true,
			"msg":   "wrong user email address or password",
		})
	}

	if foundedUser.Disabled() {
		return c.Status(fiber.StatusForbidden).JSON(fiber.Map{
			"error": true,
			"msg":   "account disabled",
		})
	}

	// Get role credentials from founded user.
	credentials, err := utils.GetCredentialsByRole(foundedUser.UserRole)
	if err != nil {
		// Return status 400 and error message.
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": true,
			"msg":   err.Error(),
		})
	}

	// Generate a new pair of access and refresh tokens.
	tokens, err := utils.GenerateNewTokens(int(foundedUser.ID), foundedUser.TokenVersion, credentials)
	if err != nil {
		// Return status 500 and token generation error.
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": true,
			"msg":   err.Error(),
		})
	}

	// Return status 200 OK.
	return c.JSON(fiber.Map{
		"error": false,
		"msg":   nil,
		"tokens": fiber.Map{
			"access":  tokens.Access,
			"refresh": tokens.Refresh,
		},
	})
}

// UserSignOut method to de-authorize user and delete refresh token from Redis.
// @Description De-authorize user and delete refresh token from Redis.
// @Summary de-authorize user and delete refresh token from Redis
// @Tags User
// @Accept json
// @Produce json
// @Success 204 {string} status "ok"
// @Security ApiKeyAuth
// @Router /v1/user/sign/out [post]
func UserSignOut(c *fiber.Ctx) error {
	// Signing out ends every session of this user: tokens are stateless, so
	// the user's token version is raised and all older tokens (access and
	// refresh, on every device) stop working.
	meta, err := utils.ExtractTokenMetadata(c)
	if err != nil {
		return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{"error": true, "msg": "invalid token"})
	}
	db := database.GetMemoryDB()
	if db == nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": true, "msg": "database not initialized"})
	}
	userPtr, err := memory.FindByID[*models.User](db, "users", uint(meta.UserID))
	if err != nil || userPtr == nil {
		return c.SendStatus(fiber.StatusNoContent)
	}
	user := *userPtr
	user.TokenVersion++
	if err := memory.Update(db, "users", &user); err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": true, "msg": err.Error()})
	}
	return c.SendStatus(fiber.StatusNoContent)
}

// AuthSetup returns whether any user exists (for register visibility on login page).
// @Description Returns has_any_user for login page register visibility.
// @Summary auth setup - has any user
// @Tags Auth
// @Produce json
// @Success 200 {object} map[string]interface{}
// @Router /v1/auth/setup [get]
func AuthSetup(c *fiber.Ctx) error {
	db := database.GetMemoryDB()
	if db == nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": true,
			"msg":   "database not initialized",
		})
	}
	hasAnyUser := len(memory.FindAll[*models.User](db, "users")) > 0
	return c.JSON(fiber.Map{
		"error": false,
		"msg":   nil,
		"data": fiber.Map{
			"has_any_user": hasAnyUser,
		},
	})
}

// AuthMe returns the current user from JWT (for "girişli mi?" check).
// @Description Returns current user from JWT.
// @Summary auth me - current user
// @Tags Auth
// @Security ApiKeyAuth
// @Produce json
// @Success 200 {object} models.User
// @Router /v1/auth/me [get]
func AuthMe(c *fiber.Ctx) error {
	claims, err := utils.ExtractTokenMetadata(c)
	if err != nil {
		return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{
			"error": true,
			"msg":   err.Error(),
		})
	}
	db := database.GetMemoryDB()
	if db == nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": true,
			"msg":   "database not initialized",
		})
	}
	userPtr, err := memory.FindByID[*models.User](db, "users", uint(claims.UserID))
	if err != nil || userPtr == nil || userPtr.Email == "" {
		return c.Status(fiber.StatusNotFound).JSON(fiber.Map{
			"error": true,
			"msg":   "user not found",
		})
	}
	user := *userPtr
	user.PasswordHash = ""

	allowedMenus := user.AllowedMenus
	if user.UserRole == repository.AdminRoleName {
		allowedMenus = repository.AllMenuPaths
	} else if len(allowedMenus) == 0 {
		allowedMenus = repository.DefaultUserMenuPaths
	}
	allowedMenus = repository.WithoutDisabledPaths(allowedMenus)

	return c.JSON(fiber.Map{
		"error": false,
		"msg":   nil,
		"data": fiber.Map{
			"id":            user.ID,
			"email":         user.Email,
			"user_status":   user.UserStatus,
			"user_role":     user.UserRole,
			"allowed_menus": allowedMenus,
		},
	})
}

// Menus returns menu items for the current user (allowed paths + name + icon). Frontend sadece route tanımlar, menü verisi backend'den.
// @Summary get menus for current user
// @Tags Auth
// @Security ApiKeyAuth
// @Produce json
// @Router /v1/menus [get]
func Menus(c *fiber.Ctx) error {
	claims, err := utils.ExtractTokenMetadata(c)
	if err != nil {
		return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{
			"error": true,
			"msg":   err.Error(),
		})
	}
	db := database.GetMemoryDB()
	if db == nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": true,
			"msg":   "database not initialized",
		})
	}
	userPtr, err := memory.FindByID[*models.User](db, "users", uint(claims.UserID))
	if err != nil || userPtr == nil {
		return c.Status(fiber.StatusNotFound).JSON(fiber.Map{
			"error": true,
			"msg":   "user not found",
		})
	}

	users := memory.FindAll[*models.User](db, "users")

	// Legacy single-user installs predate roles: a lone account with no role
	// is the owner. Never upgrade an account that already has a role — once
	// the admin is gone that would hand admin to the remaining user.
	if len(users) == 1 && userPtr.UserRole == "" {
		userPtr.UserRole = repository.AdminRoleName
	}

	items := repository.GetMenuItemsForUser(userPtr.UserRole, userPtr.AllowedMenus)
	return c.JSON(fiber.Map{
		"error": false,
		"msg":   nil,
		"data":  items,
	})
}

// Failed panel sign-ins allowed per window. Package variables so tests can
// reset them.
var (
	signInFailsPerIP    = ratelimit.New(10, 15*time.Minute)
	signInFailsPerEmail = ratelimit.New(30, 15*time.Minute)

	dummyHashOnce sync.Once
	dummyHash     string
)

// dummyPasswordHash is compared against when the address is unknown, so a
// miss takes as long as a wrong password.
func dummyPasswordHash() string {
	dummyHashOnce.Do(func() { dummyHash = utils.GeneratePassword("redock-dummy-password") })
	return dummyHash
}
