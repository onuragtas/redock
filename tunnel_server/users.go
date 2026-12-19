package tunnel_server

import (
	"errors"
	"fmt"
	"log"
	"net/mail"
	"strings"
	"time"

	"redock/pkg/utils"
	"redock/platform/memory"
)

const (
	minTunnelPasswordLen = 10
	maxTunnelPasswordLen = 72 // bcrypt reads at most 72 bytes
	// maxPendingTunnelUsers caps registrations waiting for approval, so an open
	// registration form cannot be used to fill the database.
	maxPendingTunnelUsers = 50
)

// ErrInvalidCredentials is the one answer a failed login gets, whether the
// address is unknown, the password wrong, or the account not (yet) active:
// anything more specific tells a stranger which addresses have accounts.
var ErrInvalidCredentials = errors.New("invalid credentials")

// ErrRegistrationFull is returned while too many registrations wait for approval.
var ErrRegistrationFull = errors.New("registration is temporarily closed, try again later")

// dummyPasswordHash is compared against when the address is unknown, so a
// failed login takes as long whether or not the account exists.
var dummyPasswordHash = utils.GeneratePassword("redock-tunnel-dummy-password")

func normalizeEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

func validateRegistration(email, password string) error {
	if email == "" || len(email) > 254 {
		return fmt.Errorf("a valid e-mail address is required")
	}
	if addr, err := mail.ParseAddress(email); err != nil || addr.Address != email {
		return fmt.Errorf("a valid e-mail address is required")
	}
	if len(password) < minTunnelPasswordLen {
		return fmt.Errorf("password must be at least %d characters", minTunnelPasswordLen)
	}
	if len(password) > maxTunnelPasswordLen {
		return fmt.Errorf("password must be at most %d characters", maxTunnelPasswordLen)
	}
	return nil
}

// RegisterTunnelUser records a registration that waits for an admin. It never
// issues a token. Registering an address that already has an account looks
// the same as a new registration and changes nothing.
func RegisterTunnelUser(email, password string) error {
	email = normalizeEmail(email)
	if err := validateRegistration(email, password); err != nil {
		return err
	}
	if FindTunnelUserByEmail(email) != nil {
		return nil
	}
	if countTunnelUsers(TunnelUserPending) >= maxPendingTunnelUsers {
		return ErrRegistrationFull
	}
	u := &TunnelUser{
		Email:        email,
		PasswordHash: utils.GeneratePassword(password),
		Status:       TunnelUserPending,
	}
	if err := CreateTunnelUser(u); err != nil {
		return fmt.Errorf("create tunnel user: %w", err)
	}
	notifyTunnelEvent("tunnel-user-registered:"+email, "Tunnel registration waiting for approval",
		fmt.Sprintf("%s registered for the tunnel server. Approve or delete it under Tunnel Server > Users.", email))
	return nil
}

// LoginTunnelUser verifies email/password of an active user and returns a token.
func LoginTunnelUser(email, password string) (string, error) {
	email = normalizeEmail(email)
	if email == "" || password == "" {
		return "", ErrInvalidCredentials
	}
	u := FindTunnelUserByEmail(email)
	if u == nil {
		utils.ComparePasswords(dummyPasswordHash, password)
		return "", ErrInvalidCredentials
	}
	if !utils.ComparePasswords(u.PasswordHash, password) {
		return "", ErrInvalidCredentials
	}
	if u.EffectiveStatus() != TunnelUserActive {
		return "", ErrInvalidCredentials
	}
	return GenerateUserToken(u)
}

// AllTunnelUsers returns every tunnel user.
func AllTunnelUsers() []*TunnelUser {
	return memory.FindAll[*TunnelUser](GetDB(), TableTunnelUsers)
}

func countTunnelUsers(status string) int {
	n := 0
	for _, u := range AllTunnelUsers() {
		if u.EffectiveStatus() == status {
			n++
		}
	}
	return n
}

// ApproveTunnelUser makes a pending or disabled user active.
func ApproveTunnelUser(id uint) (*TunnelUser, error) {
	u, err := FindTunnelUserByID(id)
	if err != nil || u == nil {
		return nil, fmt.Errorf("user not found")
	}
	now := time.Now()
	u.Status = TunnelUserActive
	u.ApprovedAt = &now
	if err := memory.Update[*TunnelUser](GetDB(), TableTunnelUsers, u); err != nil {
		return nil, err
	}
	return u, nil
}

// DisableTunnelUser blocks the user: every token they hold stops working and
// their live daemon connections are closed.
func DisableTunnelUser(id uint) (*TunnelUser, error) {
	u, err := FindTunnelUserByID(id)
	if err != nil || u == nil {
		return nil, fmt.Errorf("user not found")
	}
	u.Status = TunnelUserDisabled
	u.TokenVersion++
	if err := memory.Update[*TunnelUser](GetDB(), TableTunnelUsers, u); err != nil {
		return nil, err
	}
	DisconnectPrincipal(Principal{Kind: PrincipalUser, UserID: u.ID})
	return u, nil
}

// DeleteTunnelUser removes the user and every domain they own (gateway routes
// and DNS records included), and closes their connections.
func DeleteTunnelUser(id uint) error {
	u, err := FindTunnelUserByID(id)
	if err != nil || u == nil {
		return fmt.Errorf("user not found")
	}
	DisconnectPrincipal(Principal{Kind: PrincipalUser, UserID: u.ID})
	for _, d := range FindDomainsByUserID(u.ID) {
		if err := DeleteDomainFully(d); err != nil {
			log.Printf("tunnel_server: delete domain %s of user %d: %v", d.FullDomain, u.ID, err)
		}
	}
	return memory.Delete[*TunnelUser](GetDB(), TableTunnelUsers, u.ID)
}

// DeleteDomainFully tears a domain down: closes its binding, removes its
// gateway routes and DNS record, and deletes it.
func DeleteDomainFully(d *TunnelDomain) error {
	if d == nil {
		return nil
	}
	DisconnectDomain(d.FullDomain)
	if err := RemoveTunnelDomainFromGateway(d); err != nil {
		log.Printf("tunnel_server: remove %s from gateway: %v", d.FullDomain, err)
	}
	if d.CloudflareRecordID != "" {
		if cfg := GetConfig(); cfg != nil && cfg.CloudflareZoneID != "" {
			// A failure leaves the record behind; SweepOrphanDNSRecords
			// removes it later, so the domain is still deleted here.
			if err := DeleteTunnelDNSRecord(cfg.CloudflareZoneID, d.CloudflareRecordID); err != nil {
				log.Printf("tunnel_server: delete DNS record of %s (left for the orphan sweep): %v", d.FullDomain, err)
			}
		}
	}
	return DeleteDomainByID(d.ID)
}
