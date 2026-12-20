package api_gateway

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/acme"
)

const (
	letsEncryptProductionURL = "https://acme-v02.api.letsencrypt.org/directory"
	letsEncryptStagingURL    = "https://acme-staging-v02.api.letsencrypt.org/directory"
)

// ACMEClient handles ACME protocol for Let's Encrypt
type ACMEClient struct {
	directoryURL string
	email        string
	accountKey   crypto.PrivateKey
	accountURL   string
	directory    *acmeDirectory
	nonce        string
	workDir      string
	mu           sync.Mutex
	httpClient   *http.Client
}

type acmeDirectory struct {
	NewNonce   string `json:"newNonce"`
	NewAccount string `json:"newAccount"`
	NewOrder   string `json:"newOrder"`
	RevokeCert string `json:"revokeCert"`
	KeyChange  string `json:"keyChange"`
}

type acmeOrder struct {
	Status         string   `json:"status"`
	Expires        string   `json:"expires"`
	Identifiers    []acmeID `json:"identifiers"`
	Authorizations []string `json:"authorizations"`
	Finalize       string   `json:"finalize"`
	Certificate    string   `json:"certificate"`
}

type acmeID struct {
	Type  string `json:"type"`
	Value string `json:"value"`
}

type acmeAuthorization struct {
	Status     string          `json:"status"`
	Expires    string          `json:"expires"`
	Identifier acmeID          `json:"identifier"`
	Challenges []acmeChallenge `json:"challenges"`
}

type acmeChallenge struct {
	Type   string `json:"type"`
	URL    string `json:"url"`
	Token  string `json:"token"`
	Status string `json:"status"`
}

// CertificateRenewer manages automatic certificate renewal
type CertificateRenewer struct {
	gateway  *Gateway
	stopChan chan struct{}
	running  bool
	mu       sync.Mutex
}

var (
	certRenewer     *CertificateRenewer
	certRenewerOnce sync.Once
	httpChallenges  = make(map[string]string)
	challengesMu    sync.RWMutex
)

// GetCertificateRenewer returns the singleton certificate renewer
func GetCertificateRenewer(g *Gateway) *CertificateRenewer {
	certRenewerOnce.Do(func() {
		certRenewer = &CertificateRenewer{
			gateway:  g,
			stopChan: make(chan struct{}),
		}
	})
	return certRenewer
}

// Start starts the certificate renewal scheduler
func (r *CertificateRenewer) Start() {
	r.mu.Lock()
	if r.running {
		r.mu.Unlock()
		return
	}
	r.running = true
	r.stopChan = make(chan struct{})
	r.mu.Unlock()

	go r.renewLoop()
	log.Println("API Gateway: Certificate renewal scheduler started")
}

// Stop stops the certificate renewal scheduler
func (r *CertificateRenewer) Stop() {
	r.mu.Lock()
	defer r.mu.Unlock()

	if !r.running {
		return
	}

	close(r.stopChan)
	r.running = false
	log.Println("API Gateway: Certificate renewal scheduler stopped")
}

// renewLoop checks for certificate renewal every hour
func (r *CertificateRenewer) renewLoop() {
	ticker := time.NewTicker(1 * time.Hour)
	defer ticker.Stop()

	// Check immediately on start
	r.checkAndRenew()

	for {
		select {
		case <-r.stopChan:
			return
		case <-ticker.C:
			r.checkAndRenew()
		}
	}
}

// checkAndRenew checks if certificate needs renewal and renews if necessary
func (r *CertificateRenewer) checkAndRenew() {
	config := r.gateway.GetConfig()
	if config.LetsEncrypt == nil || !config.LetsEncrypt.Enabled || !config.LetsEncrypt.AutoRenew {
		return
	}

	expiresAtStr := config.LetsEncrypt.ExpiresAt
	if expiresAtStr == "" {
		// Read expiry from cert file (e.g. after config load or restart)
		certPath := config.TLSCertFile
		if certPath != "" {
			if data, err := os.ReadFile(certPath); err == nil {
				block, _ := pem.Decode(data)
				if block != nil {
					if cert, err := x509.ParseCertificate(block.Bytes); err == nil {
						expiresAtStr = cert.NotAfter.Format(time.RFC3339)
					}
				}
			}
		}
	}
	if expiresAtStr == "" {
		return
	}

	expiresAt, err := time.Parse(time.RFC3339, expiresAtStr)
	if err != nil {
		log.Printf("API Gateway: Failed to parse certificate expiry: %v", err)
		return
	}

	renewBeforeDays := config.LetsEncrypt.RenewBeforeDays
	if renewBeforeDays <= 0 {
		renewBeforeDays = 30 // Default: renew 30 days before expiry
	}

	renewAt := expiresAt.AddDate(0, 0, -renewBeforeDays)
	if time.Now().Before(renewAt) {
		log.Printf("API Gateway: Certificate valid until %s, renewal not needed yet", expiresAt.Format(time.RFC3339))
		return
	}

	log.Printf("API Gateway: Certificate expires on %s, starting renewal...", expiresAt.Format(time.RFC3339))

	err = r.gateway.RequestCertificate()
	if err != nil {
		log.Printf("API Gateway: Certificate renewal failed: %v", err)
	} else {
		log.Println("API Gateway: Certificate renewed successfully")
	}
}

// IsRunning returns whether the renewer is running
func (r *CertificateRenewer) IsRunning() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.running
}

// NewACMEClient creates a new ACME client
func NewACMEClient(email string, staging bool, workDir string) (*ACMEClient, error) {
	directoryURL := letsEncryptProductionURL
	if staging {
		directoryURL = letsEncryptStagingURL
	}

	client := &ACMEClient{
		directoryURL: directoryURL,
		email:        email,
		workDir:      workDir,
		httpClient: &http.Client{
			Timeout: 30 * time.Second,
		},
	}

	// Load or create account key
	if err := client.loadOrCreateAccountKey(); err != nil {
		return nil, fmt.Errorf("failed to load/create account key: %w", err)
	}

	// Fetch directory
	if err := client.fetchDirectory(); err != nil {
		return nil, fmt.Errorf("failed to fetch ACME directory: %w", err)
	}

	return client, nil
}

func (c *ACMEClient) loadOrCreateAccountKey() error {
	keyPath := filepath.Join(c.workDir, "data", "acme_account.key")

	// Try to load existing key
	if data, err := os.ReadFile(keyPath); err == nil {
		block, _ := pem.Decode(data)
		if block != nil {
			key, err := x509.ParseECPrivateKey(block.Bytes)
			if err == nil {
				c.accountKey = key
				return nil
			}
		}
	}

	// Create new key
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}

	// Save key
	keyBytes, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return err
	}

	block := &pem.Block{
		Type:  "EC PRIVATE KEY",
		Bytes: keyBytes,
	}

	os.MkdirAll(filepath.Dir(keyPath), 0755)
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(block), 0600); err != nil {
		return err
	}

	c.accountKey = key
	return nil
}

func (c *ACMEClient) fetchDirectory() error {
	resp, err := c.httpClient.Get(c.directoryURL)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("directory request failed: %s", resp.Status)
	}

	c.directory = &acmeDirectory{}
	return json.NewDecoder(resp.Body).Decode(c.directory)
}

func (c *ACMEClient) getNonce() (string, error) {
	if c.nonce != "" {
		nonce := c.nonce
		c.nonce = ""
		return nonce, nil
	}

	resp, err := c.httpClient.Head(c.directory.NewNonce)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	return resp.Header.Get("Replay-Nonce"), nil
}

// RequestCertificate requests a new certificate from Let's Encrypt (ACME HTTP-01).
// It uses the current gateway config's LetsEncrypt domain list.
func (g *Gateway) RequestCertificate() error {
	config := g.GetConfig()
	if config.LetsEncrypt == nil || !config.LetsEncrypt.Enabled {
		return errors.New("Let's Encrypt is not enabled")
	}
	// Single source of truth: the certificate SAN list is the hosts of every
	// enabled route that opted into Let's Encrypt. Nothing is stored separately.
	domains := g.collectLetsEncryptDomains()
	if len(domains) == 0 {
		return errors.New("no domains for Let's Encrypt; enable it on a route that has a host set")
	}
	return g.requestCertificateWithLEConfig(config.LetsEncrypt, domains)
}

// collectLetsEncryptDomains returns the unique, non-wildcard hosts of every
// enabled route that opted into Let's Encrypt. This is the only source of cert
// domains; wildcard hosts are skipped because HTTP-01 cannot validate them.
func (g *Gateway) collectLetsEncryptDomains() []string {
	config := g.GetConfig()
	seen := make(map[string]bool)
	domains := make([]string, 0)
	for _, route := range config.Routes {
		if !route.LetsEncrypt || !route.Enabled {
			continue
		}
		for _, h := range route.Hosts {
			h = strings.TrimSpace(h)
			if h == "" || seen[h] || strings.Contains(h, "*") {
				continue
			}
			seen[h] = true
			domains = append(domains, h)
		}
	}
	return domains
}

// certCoversDomains reports whether the on-disk certificate already includes
// every domain in want as a SAN. Used to skip redundant ACME requests.
func (g *Gateway) certCoversDomains(want []string) bool {
	if len(want) == 0 {
		return true
	}
	certPath := g.GetConfig().TLSCertFile
	if certPath == "" {
		return false
	}
	data, err := os.ReadFile(certPath)
	if err != nil {
		return false
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return false
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return false
	}
	have := make(map[string]bool, len(cert.DNSNames))
	for _, d := range cert.DNSNames {
		have[strings.ToLower(strings.TrimSpace(d))] = true
	}
	for _, d := range want {
		if !have[strings.ToLower(strings.TrimSpace(d))] {
			return false
		}
	}
	return true
}

// ReissueCertificateIfNeeded re-issues the certificate in the background when a
// route's Let's Encrypt settings change introduce a host the current cert does
// not yet cover. It is a no-op when Let's Encrypt is disabled, there are no
// domains, the cert already covers them, or another re-issue is already running.
// Removed domains are not actively dropped here (the cert keeps the extra SAN
// until the next renewal) to stay within ACME rate limits.
func (g *Gateway) ReissueCertificateIfNeeded() {
	config := g.GetConfig()
	if config.LetsEncrypt == nil || !config.LetsEncrypt.Enabled {
		return
	}
	want := g.collectLetsEncryptDomains()
	if len(want) == 0 || g.certCoversDomains(want) {
		return
	}
	if !atomic.CompareAndSwapInt32(&g.certReissuing, 0, 1) {
		return // a re-issue is already in flight
	}
	go func() {
		defer atomic.StoreInt32(&g.certReissuing, 0)

		// Wait for the gateway to be serving so the ACME HTTP-01 challenge can be answered.
		const pollInterval = 200 * time.Millisecond
		const maxWait = 15 * time.Second
		deadline := time.Now().Add(maxWait)
		for !g.IsRunning() {
			if time.Now().After(deadline) {
				log.Printf("API Gateway: gateway not running, skipping auto certificate re-issue for %v", want)
				return
			}
			time.Sleep(pollInterval)
		}
		// Small settle delay so freshly added routes/DNS are reachable.
		time.Sleep(3 * time.Second)

		log.Printf("API Gateway: route SSL change detected, re-issuing certificate for %v", want)
		if err := g.RequestCertificate(); err != nil {
			log.Printf("API Gateway: auto certificate re-issue failed: %v", err)
		}
	}()
}

func (g *Gateway) requestCertificateWithLEConfig(leConfig *LetsEncryptConfig, domains []string) error {
	if len(domains) == 0 {
		return errors.New("no domains configured for Let's Encrypt")
	}
	if leConfig.Email == "" {
		return errors.New("email is required for Let's Encrypt")
	}

	log.Printf("API Gateway: Requesting Let's Encrypt certificate for domains: %v (production)", domains)

	certPath := filepath.Join(g.workDir, "data", "tls.crt")
	keyPath := filepath.Join(g.workDir, "data", "tls.key")

	if err := obtainCertificateViaACME(g.workDir, leConfig, domains, certPath, keyPath); err != nil {
		return fmt.Errorf("Let's Encrypt: %w", err)
	}

	expiresAt := time.Now().AddDate(0, 0, 90).Format(time.RFC3339)
	if certData, err := os.ReadFile(certPath); err == nil {
		if block, _ := pem.Decode(certData); block != nil {
			if cert, err := x509.ParseCertificate(block.Bytes); err == nil {
				expiresAt = cert.NotAfter.Format(time.RFC3339)
			}
		}
	}

	g.mu.Lock()
	g.config.TLSCertFile = certPath
	g.config.TLSKeyFile = keyPath
	g.config.HTTPSEnabled = true
	if g.config.LetsEncrypt != nil {
		g.config.LetsEncrypt.CertificateReady = true
		g.config.LetsEncrypt.LastRenewAt = time.Now().Format(time.RFC3339)
		g.config.LetsEncrypt.ExpiresAt = expiresAt
	}
	g.mu.Unlock()

	if err := g.SaveConfig(); err != nil {
		return fmt.Errorf("failed to save config: %w", err)
	}

	log.Println("API Gateway: Let's Encrypt certificate obtained successfully")
	return nil
}

// obtainCertificateViaACME runs the ACME flow (HTTP-01) and writes cert and key to the given paths.
// Always uses Let's Encrypt production; staging is no longer configurable.
func obtainCertificateViaACME(workDir string, cfg *LetsEncryptConfig, wantDomains []string, certPath, keyPath string) error {
	dirURL := acme.LetsEncryptURL

	accountKey, err := loadOrCreateACMEAccountKey(workDir)
	if err != nil {
		return fmt.Errorf("account key: %w", err)
	}

	acmeClient := &acme.Client{
		Key:          accountKey,
		DirectoryURL: dirURL,
		HTTPClient:   &http.Client{Timeout: 30 * time.Second},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	// Register account (ignore if already exists)
	_, err = acmeClient.Register(ctx, &acme.Account{
		Contact: []string{"mailto:" + strings.TrimSpace(cfg.Email)},
	}, acme.AcceptTOS)
	if err != nil && !errors.Is(err, acme.ErrAccountAlreadyExists) {
		return fmt.Errorf("register: %w", err)
	}

	domains := make([]string, 0, len(wantDomains))
	for _, d := range wantDomains {
		d = strings.TrimSpace(d)
		if d != "" && !strings.Contains(d, "*") {
			domains = append(domains, d)
		}
	}
	if len(domains) == 0 {
		return errors.New("no valid non-wildcard domains (HTTP-01 does not support wildcards)")
	}

	// Create order
	order, err := acmeClient.AuthorizeOrder(ctx, acme.DomainIDs(domains...))
	if err != nil {
		return fmt.Errorf("authorize order: %w", err)
	}

	// Fulfill HTTP-01 challenges for each authorization
	for _, authURL := range order.AuthzURLs {
		auth, err := acmeClient.GetAuthorization(ctx, authURL)
		if err != nil {
			return fmt.Errorf("get authorization: %w", err)
		}
		if auth.Status == acme.StatusValid {
			continue
		}
		var http01 *acme.Challenge
		for _, c := range auth.Challenges {
			if c.Type == "http-01" {
				http01 = c
				break
			}
		}
		if http01 == nil {
			return fmt.Errorf("no http-01 challenge for %s", auth.Identifier.Value)
		}
		response, err := acmeClient.HTTP01ChallengeResponse(http01.Token)
		if err != nil {
			return fmt.Errorf("challenge response: %w", err)
		}
		SetACMEChallenge(http01.Token, response)
		if _, err = acmeClient.Accept(ctx, http01); err != nil {
			ClearACMEChallenge(http01.Token)
			return fmt.Errorf("accept challenge: %w", err)
		}
		if _, err = acmeClient.WaitAuthorization(ctx, authURL); err != nil {
			ClearACMEChallenge(http01.Token)
			return fmt.Errorf("wait authorization %s: %w", auth.Identifier.Value, err)
		}
		ClearACMEChallenge(http01.Token)
	}

	// Wait for order to be ready
	order, err = acmeClient.WaitOrder(ctx, order.URI)
	if err != nil {
		return fmt.Errorf("wait order: %w", err)
	}

	// Create CSR and certificate key
	certKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return fmt.Errorf("generate cert key: %w", err)
	}

	csrTemplate := &x509.CertificateRequest{
		Subject:   pkix.Name{CommonName: domains[0]},
		DNSNames:  domains,
		Signature: nil,
	}
	csrDER, err := x509.CreateCertificateRequest(rand.Reader, csrTemplate, certKey)
	if err != nil {
		return fmt.Errorf("create CSR: %w", err)
	}

	derChains, _, err := acmeClient.CreateOrderCert(ctx, order.FinalizeURL, csrDER, true)
	if err != nil {
		return fmt.Errorf("create order cert: %w", err)
	}

	// Write certificate chain (PEM)
	os.MkdirAll(filepath.Dir(certPath), 0755)
	certFile, err := os.Create(certPath)
	if err != nil {
		return fmt.Errorf("create cert file: %w", err)
	}
	for _, der := range derChains {
		if err := pem.Encode(certFile, &pem.Block{Type: "CERTIFICATE", Bytes: der}); err != nil {
			certFile.Close()
			return fmt.Errorf("write cert: %w", err)
		}
	}
	if err := certFile.Close(); err != nil {
		return err
	}

	// Write private key (PEM)
	keyBytes, err := x509.MarshalECPrivateKey(certKey)
	if err != nil {
		return fmt.Errorf("marshal key: %w", err)
	}
	keyFile, err := createPrivateFile(keyPath)
	if err != nil {
		return fmt.Errorf("create key file: %w", err)
	}
	if err := pem.Encode(keyFile, &pem.Block{Type: "EC PRIVATE KEY", Bytes: keyBytes}); err != nil {
		keyFile.Close()
		return fmt.Errorf("write key: %w", err)
	}
	return keyFile.Close()
}

func loadOrCreateACMEAccountKey(workDir string) (crypto.Signer, error) {
	keyPath := filepath.Join(workDir, "data", "acme_account.key")
	if data, err := os.ReadFile(keyPath); err == nil {
		block, _ := pem.Decode(data)
		if block != nil {
			key, err := x509.ParseECPrivateKey(block.Bytes)
			if err == nil {
				return key, nil
			}
		}
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	keyBytes, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, err
	}
	os.MkdirAll(filepath.Dir(keyPath), 0755)
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyBytes}), 0600); err != nil {
		return nil, err
	}
	return key, nil
}

// generateSelfSignedCert generates a self-signed certificate for the given domains
func generateSelfSignedCert(domains []string, certPath, keyPath string) error {
	// Generate private key
	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}

	// Create certificate template
	serialNumber, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return err
	}

	now := time.Now()
	template := x509.Certificate{
		SerialNumber: serialNumber,
		Subject: pkix.Name{
			Organization: []string{"Redock API Gateway"},
			CommonName:   domains[0],
		},
		NotBefore:             now,
		NotAfter:              now.AddDate(0, 0, 90), // 90 days validity
		KeyUsage:              x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}

	// Add domains to SAN
	for _, domain := range domains {
		if strings.Contains(domain, "*") {
			// Wildcard domain
			template.DNSNames = append(template.DNSNames, domain)
		} else {
			template.DNSNames = append(template.DNSNames, domain)
		}
	}

	// Create certificate
	certDER, err := x509.CreateCertificate(rand.Reader, &template, &template, &privateKey.PublicKey, privateKey)
	if err != nil {
		return err
	}

	// Save certificate
	os.MkdirAll(filepath.Dir(certPath), 0755)
	certFile, err := os.Create(certPath)
	if err != nil {
		return err
	}
	defer certFile.Close()

	if err := pem.Encode(certFile, &pem.Block{Type: "CERTIFICATE", Bytes: certDER}); err != nil {
		return err
	}

	// Save private key
	keyBytes, err := x509.MarshalECPrivateKey(privateKey)
	if err != nil {
		return err
	}

	keyFile, err := createPrivateFile(keyPath)
	if err != nil {
		return err
	}
	defer keyFile.Close()

	if err := pem.Encode(keyFile, &pem.Block{Type: "EC PRIVATE KEY", Bytes: keyBytes}); err != nil {
		return err
	}

	return nil
}

// GetCertificateInfo returns information about the current certificate
func (g *Gateway) GetCertificateInfo() map[string]interface{} {
	config := g.GetConfig()

	info := map[string]interface{}{
		"https_enabled":     config.HTTPSEnabled,
		"cert_file":         config.TLSCertFile,
		"key_file":          config.TLSKeyFile,
		"lets_encrypt":      config.LetsEncrypt != nil && config.LetsEncrypt.Enabled,
		"certificate_ready": false,
	}

	// Cert domains come solely from routes with Let's Encrypt enabled.
	leDomains := g.collectLetsEncryptDomains()
	info["lets_encrypt_domains"] = leDomains

	if config.LetsEncrypt != nil {
		info["lets_encrypt_email"] = config.LetsEncrypt.Email
		info["lets_encrypt_staging"] = config.LetsEncrypt.Staging
		info["auto_renew"] = config.LetsEncrypt.AutoRenew
		info["renew_before_days"] = config.LetsEncrypt.RenewBeforeDays
		info["last_renew_at"] = config.LetsEncrypt.LastRenewAt
		info["expires_at"] = config.LetsEncrypt.ExpiresAt
		info["certificate_ready"] = config.LetsEncrypt.CertificateReady
	}

	// Check if certificate file exists and is valid
	if config.TLSCertFile != "" {
		if certData, err := os.ReadFile(config.TLSCertFile); err == nil {
			block, _ := pem.Decode(certData)
			if block != nil {
				if cert, err := x509.ParseCertificate(block.Bytes); err == nil {
					info["cert_subject"] = cert.Subject.CommonName
					info["cert_issuer"] = cert.Issuer.CommonName
					info["cert_not_before"] = cert.NotBefore.Format(time.RFC3339)
					info["cert_not_after"] = cert.NotAfter.Format(time.RFC3339)
					info["cert_dns_names"] = cert.DNSNames
					info["cert_valid"] = time.Now().Before(cert.NotAfter) && time.Now().After(cert.NotBefore)
				}
			}
		}
	}
	// If SAN was not set from cert file, show the route-derived domains so the UI stays in sync (e.g. after enabling LE on a route, before cert is re-issued)
	if _, set := info["cert_dns_names"]; !set && len(leDomains) > 0 {
		info["cert_dns_names"] = leDomains
	}

	return info
}

// HandleACMEChallenge handles ACME HTTP-01 challenges
func HandleACMEChallenge(w http.ResponseWriter, r *http.Request) bool {
	if !strings.HasPrefix(r.URL.Path, "/.well-known/acme-challenge/") {
		return false
	}

	token := strings.TrimPrefix(r.URL.Path, "/.well-known/acme-challenge/")

	challengesMu.RLock()
	response, exists := httpChallenges[token]
	challengesMu.RUnlock()

	if !exists {
		http.Error(w, "Challenge not found", http.StatusNotFound)
		return true
	}

	w.Header().Set("Content-Type", "text/plain")
	io.WriteString(w, response)
	return true
}

// SetACMEChallenge sets an ACME challenge response
func SetACMEChallenge(token, response string) {
	challengesMu.Lock()
	httpChallenges[token] = response
	challengesMu.Unlock()
}

// ClearACMEChallenge clears an ACME challenge
func ClearACMEChallenge(token string) {
	challengesMu.Lock()
	delete(httpChallenges, token)
	challengesMu.Unlock()
}

// Helper function to create a simple JWS (JSON Web Signature)
// This is a simplified implementation - in production, use a proper JWT library
func createJWS(key *ecdsa.PrivateKey, protected, payload []byte) ([]byte, error) {
	// This is a placeholder - full implementation would require proper JWS creation
	return bytes.Join([][]byte{protected, payload}, []byte(".")), nil
}

// ObtainCertificate issues a Let's Encrypt certificate for the given domains
// into certPath/keyPath, reusing the gateway's ACME account and its port-80
// HTTP-01 responder. Exported so other services — the mail server, whose
// hostname needs its own certificate — can be issued one without duplicating
// the ACME plumbing.
//
// The gateway must be listening on port 80 for the challenge to be answered.
func ObtainCertificate(workDir string, cfg *LetsEncryptConfig, domains []string, certPath, keyPath string) error {
	if cfg == nil {
		return errors.New("Let's Encrypt is not configured")
	}
	if strings.TrimSpace(cfg.Email) == "" {
		return errors.New("Let's Encrypt needs a contact email address")
	}
	return obtainCertificateViaACME(workDir, cfg, domains, certPath, keyPath)
}

// ACMEReady reports whether an ACME order can succeed right now: the gateway
// has to be serving port 80 so Let's Encrypt can fetch the challenge token.
func ACMEReady() (bool, string) {
	g := GetGateway()
	if g == nil {
		return false, "the API Gateway is not initialised"
	}
	if !g.IsRunning() {
		return false, "the API Gateway must be running: Let's Encrypt validates over port 80"
	}

	config := g.GetConfig()
	if config == nil || config.LetsEncrypt == nil {
		return false, "Let's Encrypt is not configured on the API Gateway"
	}
	if strings.TrimSpace(config.LetsEncrypt.Email) == "" {
		return false, "set a Let's Encrypt contact email on the API Gateway first"
	}
	return true, ""
}

// LetsEncryptSettings returns the gateway's ACME settings (contact address,
// staging flag, renewal window) for another service to reuse.
func LetsEncryptSettings() *LetsEncryptConfig {
	g := GetGateway()
	if g == nil {
		return nil
	}
	config := g.GetConfig()
	if config == nil {
		return nil
	}
	return config.LetsEncrypt
}

// GatewayWorkDir is where the shared ACME account key lives.
func GatewayWorkDir() string {
	g := GetGateway()
	if g == nil {
		return ""
	}
	return g.workDir
}

// createPrivateFile opens path for writing as owner-only (0600). os.Create
// made new keys 0644, and an existing file keeps its old mode, so the mode
// is also set on a file that is already there.
func createPrivateFile(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return nil, err
	}
	if err := f.Chmod(0600); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}
