package models

import "redock/platform/memory"

// User struct to describe User object (memory.Entity).
// AllowedMenus: sadece user rolü için kullanılır; boşsa varsayılan menüler. admin için tüm menüler görünür.
type User struct {
	memory.BaseEntity          // id, created_at, updated_at
	Email             string   `json:"email"`
	PasswordHash      string   `json:"password_hash"`
	UserStatus        int      `json:"user_status"`
	UserRole          string   `json:"user_role"`
	AllowedMenus      []string `json:"allowed_menus,omitempty"` // görünecek menü path'leri (örn: "/", "/deployment")
	// TokenVersion is carried in every token as "tv"; raising it ends all of
	// the user's sessions (sign-out, account disabled).
	TokenVersion int `json:"token_version,omitempty"`
}

// Disabled reports whether an admin switched this account off (user_status 0).
// Admin accounts are never treated as disabled, so an older record without a
// status — or a slip in the users screen — cannot lock the owner out.
func (u *User) Disabled() bool {
	return u.UserStatus == 0 && u.UserRole != "admin"
}
