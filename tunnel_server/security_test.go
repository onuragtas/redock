package tunnel_server

import (
	"io"
	"net"
	"path/filepath"
	"testing"
	"time"

	"redock/platform/database"
	"redock/platform/jwtsecrets"
	"redock/platform/memory"

	"github.com/golang-jwt/jwt/v5"
)

func setupDB(t *testing.T) {
	t.Helper()
	db, err := memory.NewDatabase(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatalf("NewDatabase: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	must(memory.Register[*TunnelServerConfig](db, TableTunnelServerConfig))
	must(memory.Register[*TunnelUser](db, TableTunnelUsers))
	must(memory.Register[*TunnelDomain](db, TableTunnelDomains))
	must(memory.Register[*TunnelAgent](db, TableTunnelAgents))
	must(memory.Register[*TunnelAgentAssignment](db, TableTunnelAgentAssignments))
	must(memory.Register[*TunnelAgentLocal](db, TableTunnelAgentLocal))
	jwtsecrets.Ensure(nil)
	database.SetGlobalDB(db)
	ResetLimitsForTest()
}

func TestRegistrationWaitsForApproval(t *testing.T) {
	setupDB(t)
	const email, pass = "Someone@Example.com", "correct horse battery"

	if err := RegisterTunnelUser(email, pass); err != nil {
		t.Fatalf("register: %v", err)
	}
	u := FindTunnelUserByEmail("someone@example.com")
	if u == nil || u.EffectiveStatus() != TunnelUserPending {
		t.Fatalf("registered user = %+v, want pending", u)
	}
	if _, err := LoginTunnelUser(email, pass); err != ErrInvalidCredentials {
		t.Fatalf("pending login err = %v, want ErrInvalidCredentials", err)
	}
	if _, err := GenerateUserToken(u); err == nil {
		t.Fatal("a token was issued to a pending user")
	}

	if _, err := ApproveTunnelUser(u.ID); err != nil {
		t.Fatal(err)
	}
	tok, err := LoginTunnelUser(email, pass)
	if err != nil {
		t.Fatalf("approved login: %v", err)
	}
	p, err := ValidateTunnelToken(tok)
	if err != nil || !p.IsUser() || p.UserID != u.ID {
		t.Fatalf("validate = %+v, %v", p, err)
	}

	// Disabling revokes the token; approving again does not bring it back.
	if _, err := DisableTunnelUser(u.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := ValidateTunnelToken(tok); err == nil {
		t.Fatal("token of a disabled user still valid")
	}
	if _, err := ApproveTunnelUser(u.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := ValidateTunnelToken(tok); err == nil {
		t.Fatal("token issued before disable is valid again after re-approval")
	}
}

func TestRegistrationOfExistingAddressChangesNothing(t *testing.T) {
	setupDB(t)
	if err := RegisterTunnelUser("a@example.com", "first password!"); err != nil {
		t.Fatal(err)
	}
	u := FindTunnelUserByEmail("a@example.com")
	hash := u.PasswordHash
	if err := RegisterTunnelUser("A@example.com", "second password!"); err != nil {
		t.Fatalf("re-register err = %v, want nil (no hint the address exists)", err)
	}
	if FindTunnelUserByEmail("a@example.com").PasswordHash != hash {
		t.Fatal("re-registration changed the password")
	}
}

func TestRegistrationValidatesInput(t *testing.T) {
	setupDB(t)
	for _, c := range []struct{ email, pass string }{
		{"", "long enough password"},
		{"not-an-address", "long enough password"},
		{"x@example.com", "short"},
	} {
		if err := RegisterTunnelUser(c.email, c.pass); err == nil {
			t.Errorf("RegisterTunnelUser(%q, %q) accepted", c.email, c.pass)
		}
	}
}

func TestPendingRegistrationsAreCapped(t *testing.T) {
	setupDB(t)
	for i := 0; i < maxPendingTunnelUsers; i++ {
		if err := RegisterTunnelUser(string(rune('a'+i%26))+time.Now().Format("150405.000000000")+"@example.com", "long enough password"); err != nil {
			t.Fatalf("register %d: %v", i, err)
		}
	}
	if err := RegisterTunnelUser("one-more@example.com", "long enough password"); err != ErrRegistrationFull {
		t.Fatalf("err = %v, want ErrRegistrationFull", err)
	}
}

func signRaw(t *testing.T, claims jwt.MapClaims) string {
	t.Helper()
	s, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(getTunnelJWTSecret())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// Tokens from before principals existed, and the old "id 0 = admin" token,
// must not validate.
func TestOldTokenShapesAreRefused(t *testing.T) {
	setupDB(t)
	exp := time.Now().Add(time.Hour).Unix()
	for name, claims := range map[string]jwt.MapClaims{
		"legacy user":  {"iss": tunnelIssuer, "id": "1", "exp": exp},
		"legacy admin": {"iss": tunnelIssuer, "id": "0", "exp": exp},
		"kind id 0":    {"iss": tunnelIssuer, "kind": PrincipalUser, "id": "0", "tv": 0, "exp": exp},
		"agent id 0":   {"iss": tunnelIssuer, "kind": PrincipalAgent, "id": "0", "tv": 0, "exp": exp},
		"unknown kind": {"iss": tunnelIssuer, "kind": "admin", "id": "1", "tv": 0, "exp": exp},
	} {
		if p, err := ValidateTunnelToken(signRaw(t, claims)); err == nil {
			t.Errorf("%s: validated as %+v", name, p)
		}
	}
}

func TestBindRules(t *testing.T) {
	setupDB(t)
	alice := Principal{Kind: PrincipalUser, UserID: 1}
	bob := Principal{Kind: PrincipalUser, UserID: 2}
	agent7 := Principal{Kind: PrincipalAgent, AgentID: 7}
	agent8 := Principal{Kind: PrincipalAgent, AgentID: 8}

	if err := CreateAssignment(&TunnelAgentAssignment{AgentID: 7, Domain: "a7.example.com", Enabled: true, AutoConnect: true}); err != nil {
		t.Fatal(err)
	}
	alices := &TunnelDomain{UserID: 1, FullDomain: "alice.example.com"}
	agents := &TunnelDomain{AgentID: 7, FullDomain: "a7.example.com"}
	orphan := &TunnelDomain{FullDomain: "orphan.example.com"} // made by the admin outside the agent flow

	cases := []struct {
		name string
		p    Principal
		d    *TunnelDomain
		want bool
	}{
		{"owner", alice, alices, true},
		{"other user", bob, alices, false},
		{"agent on user domain", agent7, alices, false},
		{"user on agent domain", alice, agents, false},
		{"assigned agent", agent7, agents, true},
		{"other agent", agent8, agents, false},
		{"user on orphan", alice, orphan, false},
		{"agent on orphan", agent7, orphan, false},
		{"nobody", Principal{}, alices, false},
	}
	for _, c := range cases {
		if got := CanBind(c.p, c.d); got != c.want {
			t.Errorf("%s: CanBind = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestAgentEnrollment(t *testing.T) {
	setupDB(t)
	code, _, err := CreateAgentEnrollment("laptop")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := EnrollAgent("WRONGCODE", "c", "h", "u", "v"); err == nil {
		t.Fatal("wrong code enrolled")
	}
	a, secret, err := EnrollAgent(code, "c", "h", "u", "v")
	if err != nil {
		t.Fatalf("enroll: %v", err)
	}
	if _, _, err := EnrollAgent(code, "c2", "h", "u", "v"); err == nil {
		t.Fatal("an enrollment code worked twice")
	}
	if a.SecretHash == "" || a.SecretHash == secret {
		t.Fatal("secret not stored as a hash")
	}
	if _, err := AuthenticateAgent(a.ID, secret+"x"); err == nil {
		t.Fatal("wrong secret authenticated")
	}
	if _, err := AuthenticateAgent(a.ID, secret); err != nil {
		t.Fatalf("authenticate: %v", err)
	}
	tok, err := GenerateAgentToken(a)
	if err != nil {
		t.Fatal(err)
	}
	if p, err := ValidateTunnelToken(tok); err != nil || !p.IsAgent() || p.AgentID != a.ID {
		t.Fatalf("validate agent token = %+v, %v", p, err)
	}

	if err := DeleteAgentByID(a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := ValidateTunnelToken(tok); err == nil {
		t.Fatal("token of a deleted agent still valid")
	}
	if _, err := AuthenticateAgent(a.ID, secret); err == nil {
		t.Fatal("deleted agent still authenticates")
	}
}

func TestExpiredEnrollmentCodeIsRefused(t *testing.T) {
	setupDB(t)
	code, _, _ := CreateAgentEnrollment("x")
	enrollmentsMu.Lock()
	for k, e := range enrollments {
		e.expiresAt = time.Now().Add(-time.Second)
		enrollments[k] = e
	}
	enrollmentsMu.Unlock()
	if _, _, err := EnrollAgent(code, "c", "h", "u", "v"); err == nil {
		t.Fatal("expired code enrolled")
	}
}

// Agents from before enrollment existed have no secret and must not get in.
func TestLegacyKeylessAgentCannotAuthenticate(t *testing.T) {
	setupDB(t)
	legacy := &TunnelAgent{ClientID: "old"}
	if err := memory.Create[*TunnelAgent](GetDB(), TableTunnelAgents, legacy); err != nil {
		t.Fatal(err)
	}
	if _, err := AuthenticateAgent(legacy.ID, ""); err == nil {
		t.Fatal("legacy agent authenticated with empty secret")
	}
	if _, err := AuthenticateAgent(legacy.ID, hashSecret("")); err == nil {
		t.Fatal("legacy agent authenticated")
	}
}

func TestAssignmentExpiry(t *testing.T) {
	setupDB(t)
	past := time.Now().Add(-time.Minute)
	as := &TunnelAgentAssignment{AgentID: 1, Domain: "x.example.com", Enabled: true, AutoConnect: true, ExpiresAt: &past}
	if err := CreateAssignment(as); err != nil {
		t.Fatal(err)
	}
	if AgentDomainActive("x.example.com") {
		t.Fatal("expired assignment still active")
	}
	ExpireAssignments()
	got, _ := FindAssignmentByID(as.ID)
	if got.Enabled {
		t.Fatal("expired assignment not disabled")
	}
	if ClampAssignmentTTL(30 * 24 * time.Hour).After(time.Now().Add(maxAssignmentTTL + time.Minute)) {
		t.Fatal("TTL not capped")
	}
	if ClampAssignmentTTL(0) != nil {
		t.Fatal("ttl 0 should mean no expiry")
	}
}

func TestDeviceAllowlist(t *testing.T) {
	list, err := NormalizeAllowedTargets([]string{"127.0.0.1:22", " 127.0.0.1:* ", "192.168.1.20:80", "127.0.0.1:22"})
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 3 {
		t.Fatalf("normalized = %v", list)
	}
	for _, bad := range []string{"localhost:22", "0.0.0.0:22", "10.0.0.1", "10.0.0.1:0", "10.0.0.1:70000", "example.com:*"} {
		if _, err := NormalizeAllowedTargets([]string{bad}); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	cases := []struct {
		ip   string
		port int
		want bool
	}{
		{"127.0.0.1", 22, true},
		{"127.0.0.1", 6001, true}, // ip:* entry
		{"192.168.1.20", 80, true},
		{"192.168.1.20", 22, false},
		{"192.168.1.21", 80, false},
		{"10.0.0.5", 5432, false},
		{"localhost", 22, false},
	}
	for _, c := range cases {
		if got := TargetAllowed(list, c.ip, c.port); got != c.want {
			t.Errorf("TargetAllowed(%s:%d) = %v, want %v", c.ip, c.port, got, c.want)
		}
	}
	if TargetAllowed(nil, "127.0.0.1", 22) {
		t.Error("empty allowlist allowed a target")
	}
}

func TestAllowedIPsValidation(t *testing.T) {
	got, err := NormalizeAllowedIPs([]string{"203.0.113.7", "198.51.100.0/24", " ", "203.0.113.7"})
	if err != nil || len(got) != 2 {
		t.Fatalf("got %v, %v", got, err)
	}
	if _, err := NormalizeAllowedIPs([]string{"203.0.113.7", "my-home"}); err == nil {
		t.Fatal("junk entry accepted")
	}
}

func TestHostRewriteValidation(t *testing.T) {
	for _, ok := range []string{"", "app.local", "localhost:3000", "my_host-1.example.com"} {
		if !validHostRewrite(ok) {
			t.Errorf("%q refused", ok)
		}
	}
	for _, bad := range []string{"a b", "x\r\nHeader: y", "a/b", string(make([]byte, 300))} {
		if validHostRewrite(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
}

// The daemon must refuse a plaintext connection before reading any token.
func TestDaemonRefusesPlaintext(t *testing.T) {
	setupDB(t)
	server, client := net.Pipe()
	done := make(chan struct{})
	go func() {
		handleConnection(server)
		close(done)
	}()
	go func() { _, _ = client.Write([]byte("sometoken\n")) }()
	_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 64)
	n, err := client.Read(buf)
	if err != io.EOF && n > 0 {
		t.Fatalf("daemon answered a plaintext connection: %q", buf[:n])
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("daemon kept a plaintext connection open")
	}
}

func TestConnectionSlots(t *testing.T) {
	for i := 0; i < maxDaemonConnsPerIP; i++ {
		if !acquireConnSlot("198.51.100.1") {
			t.Fatalf("slot %d refused", i)
		}
	}
	if acquireConnSlot("198.51.100.1") {
		t.Fatal("per-IP limit not enforced")
	}
	if !acquireConnSlot("198.51.100.2") {
		t.Fatal("another IP refused")
	}
	for i := 0; i < maxDaemonConnsPerIP; i++ {
		releaseConnSlot("198.51.100.1")
	}
	releaseConnSlot("198.51.100.2")
	if !acquireConnSlot("198.51.100.1") {
		t.Fatal("slot not released")
	}
	releaseConnSlot("198.51.100.1")
}

func TestLimiter(t *testing.T) {
	l := newLimiter(2, time.Minute)
	if !l.Allow("k") || !l.Allow("k") {
		t.Fatal("first two refused")
	}
	if l.Allow("k") {
		t.Fatal("third allowed")
	}
	if !l.Exceeded("k") || l.Exceeded("other") {
		t.Fatal("Exceeded wrong")
	}
}
