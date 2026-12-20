package api_gateway

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	dockermanager "redock/docker-manager"
	"redock/pkg/pathutil"
	"redock/platform/database"
	"redock/platform/memguard"
	"redock/platform/memory"

	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/crypto/bcrypt"
)

var (
	gateway     *Gateway
	gatewayLock sync.Mutex
)

const (
	maxLoggedBodyBytes       = 4096
	defaultClientStatsLimit  = 2048
	defaultTopClientLimit    = 1000
	defaultNoRouteThreshold  = 5
	defaultAutoBlockDuration = 5 * time.Minute

	defaultServerReadTimeout       = 30 * time.Second
	defaultServerWriteTimeout      = 30 * time.Second
	defaultServerIdleTimeout       = 60 * time.Second
	defaultShutdownTimeout         = 10 * time.Second
	defaultRequestTimeout          = 0 // 0 = no overall request timeout (only Server.WriteTimeout caps)
	defaultUpstreamDialTimeout     = 30 * time.Second
	defaultUpstreamKeepAlive       = 30 * time.Second
	defaultUpstreamIdleConnTimeout = 90 * time.Second
	defaultTLSHandshakeTimeout     = 10 * time.Second
	defaultExpectContinueTimeout   = 1 * time.Second
	defaultHealthCheckTimeout      = 5 * time.Second
)

const (
	// defaultHealthCheckInterval is used when a service's HealthCheck.Interval is 0/unset.
	defaultHealthCheckInterval = 5 * time.Second
	// minHealthCheckInterval clamps configured intervals so a bad value can't hammer backends.
	minHealthCheckInterval = 1 * time.Second
	// healthCheckTickResolution is how often the loop wakes to decide which services are due.
	healthCheckTickResolution = 1 * time.Second
)

type resolvedTimeouts struct {
	serverRead        time.Duration
	serverWrite       time.Duration
	serverIdle        time.Duration
	shutdown          time.Duration
	request           time.Duration
	upstreamDial      time.Duration
	upstreamKeepAlive time.Duration
	upstreamIdleConn  time.Duration
	tlsHandshake      time.Duration
	expectContinue    time.Duration
	healthCheck       time.Duration
}

func (g *Gateway) resolveTimeouts() resolvedTimeouts {
	var t *TimeoutsConfig
	if g.config != nil {
		t = g.config.Timeouts
	}
	if t == nil {
		t = &TimeoutsConfig{}
	}
	pick := func(sec int, def time.Duration) time.Duration {
		if sec <= 0 {
			return def
		}
		return time.Duration(sec) * time.Second
	}
	return resolvedTimeouts{
		serverRead:        pick(t.ServerReadSec, defaultServerReadTimeout),
		serverWrite:       pick(t.ServerWriteSec, defaultServerWriteTimeout),
		serverIdle:        pick(t.ServerIdleSec, defaultServerIdleTimeout),
		shutdown:          pick(t.ShutdownSec, defaultShutdownTimeout),
		request:           pick(t.RequestTimeoutSec, defaultRequestTimeout),
		upstreamDial:      pick(t.UpstreamDialSec, defaultUpstreamDialTimeout),
		upstreamKeepAlive: pick(t.UpstreamKeepAliveSec, defaultUpstreamKeepAlive),
		upstreamIdleConn:  pick(t.UpstreamIdleConnSec, defaultUpstreamIdleConnTimeout),
		tlsHandshake:      pick(t.TLSHandshakeSec, defaultTLSHandshakeTimeout),
		expectContinue:    pick(t.ExpectContinueSec, defaultExpectContinueTimeout),
		healthCheck:       pick(t.HealthCheckSec, defaultHealthCheckTimeout),
	}
}

func (g *Gateway) buildHTTPClient() {
	to := g.resolveTimeouts()
	clientTimeout := to.request
	if clientTimeout <= 0 {
		clientTimeout = to.upstreamDial
	}
	// Timeouts may have changed; pooled upstream transports are rebuilt lazily.
	g.resetTransports()
	g.httpClient = &http.Client{
		Timeout: clientTimeout,
		Transport: &http.Transport{
			MaxIdleConns:        100,
			MaxIdleConnsPerHost: 10,
			IdleConnTimeout:     to.upstreamIdleConn,
		},
	}
}

func defaultClientSecurityConfig() *ClientSecurityConfig {
	return &ClientSecurityConfig{
		TrackingEnabled:      true,
		TopClientLimit:       defaultTopClientLimit,
		AutoBlockEnabled:     true,
		NoRouteThreshold:     defaultNoRouteThreshold,
		AutoBlockDurationSec: int(defaultAutoBlockDuration / time.Second),
	}
}

func (g *Gateway) ensureClientSecurityDefaults() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.ensureClientSecurityDefaultsLocked()
}

func (g *Gateway) ensureClientSecurityDefaultsLocked() {
	if g.config == nil {
		return
	}
	if g.config.ClientSecurity == nil {
		g.config.ClientSecurity = defaultClientSecurityConfig()
	}
	cfg := g.config.ClientSecurity
	if cfg.TopClientLimit <= 0 {
		cfg.TopClientLimit = defaultTopClientLimit
	}
	if cfg.NoRouteThreshold <= 0 {
		cfg.NoRouteThreshold = defaultNoRouteThreshold
	}
	if cfg.AutoBlockDurationSec <= 0 {
		cfg.AutoBlockDurationSec = int(defaultAutoBlockDuration / time.Second)
	}
}

func (g *Gateway) refreshClientSecurity() {
	g.ensureClientSecurityDefaults()
	g.applyManualBlocks()
}

func (g *Gateway) applyManualBlocks() {
	g.mu.RLock()
	var manualBlocks []ManualBlockConfig
	if g.config != nil && g.config.ClientSecurity != nil {
		manualBlocks = append(manualBlocks, g.config.ClientSecurity.ManualBlocks...)
	}
	g.mu.RUnlock()

	g.clientStatsMu.Lock()
	now := time.Now()
	for _, tracker := range g.clientStats {
		if tracker.manualBlocked {
			tracker.manualBlocked = false
			if tracker.blockedUntil.IsZero() || tracker.blockedUntil.Before(now) {
				tracker.blockedUntil = time.Time{}
				tracker.blockReason = ""
				tracker.blockedAt = time.Time{}
			}
		}
	}

	applied := make([]BlockedClient, 0, len(manualBlocks))
	for _, entry := range manualBlocks {
		if entry.IP == "" {
			continue
		}
		tracker := g.getOrCreateClientTrackerLocked(entry.IP)
		tracker.manualBlocked = true
		tracker.blockReason = entry.Reason
		if tracker.blockReason == "" {
			tracker.blockReason = "manually blocked"
		}
		tracker.blockedAt = parseTimeOrNow(entry.BlockedAt)
		if entry.ExpiresAt != "" {
			tracker.blockedUntil = parseTime(entry.ExpiresAt)
		} else {
			tracker.blockedUntil = time.Time{}
		}
		applied = append(applied, BlockedClient{
			IP:           entry.IP,
			Manual:       true,
			BlockedAt:    tracker.blockedAt,
			BlockedUntil: tracker.blockedUntil,
			Reason:       tracker.blockReason,
		})
	}
	g.clientStatsMu.Unlock()

	for _, entry := range applied {
		g.persistBlockEntry(entry)
	}
}

func parseTimeOrNow(value string) time.Time {
	if t := parseTime(value); !t.IsZero() {
		return t
	}
	return time.Now()
}

func parseTime(value string) time.Time {
	if value == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}
	}
	return t
}

func (g *Gateway) db() *memory.Database {
	return database.GetMemoryDB()
}

func (g *Gateway) loadBlockList() {
	db := g.db()
	if db != nil {
		all := memory.FindAll[*ApiGatewayBlockEntity](db, tableApiGatewayBlocks)
		now := time.Now()
		valid := make([]BlockedClient, 0, len(all))
		for _, e := range all {
			if e.IP == "" {
				continue
			}
			if !e.Manual && !e.BlockedUntil.IsZero() && e.BlockedUntil.Before(now) {
				_ = memory.Delete[*ApiGatewayBlockEntity](db, tableApiGatewayBlocks, e.GetID())
				continue
			}
			valid = append(valid, BlockedClient{
				IP:           e.IP,
				Manual:       e.Manual,
				BlockedAt:    e.BlockedAt,
				BlockedUntil: e.BlockedUntil,
				Reason:       e.Reason,
			})
		}
		g.blockListMu.Lock()
		g.persistentBlocks = make(map[string]BlockedClient, len(valid))
		for _, entry := range valid {
			g.persistentBlocks[entry.IP] = entry
		}
		g.blockListMu.Unlock()
		g.applyPersistentBlocks(valid)
		return
	}
	g.blockListMu.Lock()
	if g.persistentBlocks == nil {
		g.persistentBlocks = make(map[string]BlockedClient)
	}
	g.blockListMu.Unlock()
}

func (g *Gateway) applyPersistentBlocks(entries []BlockedClient) {
	if len(entries) == 0 {
		return
	}
	g.clientStatsMu.Lock()
	defer g.clientStatsMu.Unlock()
	for _, entry := range entries {
		tracker := g.getOrCreateClientTrackerLocked(entry.IP)
		tracker.blockedAt = entry.BlockedAt
		tracker.blockedUntil = entry.BlockedUntil
		tracker.blockReason = entry.Reason
		tracker.manualBlocked = entry.Manual
	}
}

func (g *Gateway) persistBlockEntry(entry BlockedClient) {
	if entry.IP == "" {
		return
	}
	g.blockListMu.Lock()
	if g.persistentBlocks == nil {
		g.persistentBlocks = make(map[string]BlockedClient)
	}
	g.persistentBlocks[entry.IP] = entry
	entries := g.blockMapToSliceLocked()
	g.blockListMu.Unlock()

	db := g.db()
	if db != nil {
		existing := memory.Where[*ApiGatewayBlockEntity](db, tableApiGatewayBlocks, "IP", entry.IP)
		entity := &ApiGatewayBlockEntity{
			IP:           entry.IP,
			Manual:       entry.Manual,
			BlockedAt:    entry.BlockedAt,
			BlockedUntil: entry.BlockedUntil,
			Reason:       entry.Reason,
		}
		if len(existing) > 0 {
			entity.BaseEntity = existing[0].BaseEntity
			_ = memory.Update(db, tableApiGatewayBlocks, entity)
		} else {
			_ = memory.Create(db, tableApiGatewayBlocks, entity)
		}
		return
	}
	g.writeBlockList(entries)
}

func (g *Gateway) removePersistentBlock(ip string) {
	if ip == "" {
		return
	}
	g.blockListMu.Lock()
	if g.persistentBlocks == nil {
		g.blockListMu.Unlock()
		return
	}
	if _, ok := g.persistentBlocks[ip]; !ok {
		g.blockListMu.Unlock()
		return
	}
	delete(g.persistentBlocks, ip)
	entries := g.blockMapToSliceLocked()
	g.blockListMu.Unlock()

	db := g.db()
	if db != nil {
		existing := memory.Where[*ApiGatewayBlockEntity](db, tableApiGatewayBlocks, "IP", ip)
		for _, e := range existing {
			_ = memory.Delete[*ApiGatewayBlockEntity](db, tableApiGatewayBlocks, e.GetID())
		}
		return
	}
	g.writeBlockList(entries)
}

func (g *Gateway) blockMapToSliceLocked() []BlockedClient {
	entries := make([]BlockedClient, 0, len(g.persistentBlocks))
	for _, entry := range g.persistentBlocks {
		entries = append(entries, entry)
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].Manual == entries[j].Manual {
			return entries[i].IP < entries[j].IP
		}
		return entries[i].Manual && !entries[j].Manual
	})
	return entries
}

func (g *Gateway) writeBlockList(entries []BlockedClient) {
	// Block list is persisted only in memory DB (api_gateway_blocks table). No file write.
	_ = entries
}

// Init initializes the API Gateway
func Init(dm *dockermanager.DockerEnvironmentManager) {
	gateway = NewGateway(dm.GetWorkDir())
	registerMemoryRelievers()
}

// GetGateway returns the singleton gateway instance
func GetGateway() *Gateway {
	return gateway
}

// NewGateway creates a new Gateway instance
func NewGateway(workDir string) *Gateway {
	g := &Gateway{
		services:         make(map[string]*Service),
		upstreams:        make(map[string]*Upstream),
		upstreamRuntimes: make(map[string]*upstreamRuntime),
		serviceHealth:    make(map[string]*ServiceHealth),
		lastHealthCheck:  make(map[string]time.Time),
		stopChan:         make(chan struct{}),
		workDir:          workDir,
		stats: &gatewayStatsTracker{
			startTime:    time.Now(),
			serviceStats: make(map[string]*serviceStatsTracker),
		},
		clientStats:      make(map[string]*clientStatsTracker),
		clientStatsLimit: defaultClientStatsLimit,
		persistentBlocks: make(map[string]BlockedClient),
	}
	g.loadConfig()
	g.buildHTTPClient()
	return g
}

// loadConfig loads the gateway configuration from memory DB only
func (g *Gateway) loadConfig() {
	defaultConfig := func() {
		g.config = &GatewayConfig{
			ConfigVersion:    currentConfigVersion,
			HTTPPort:         8080,
			HTTPSPort:        8081,
			HTTPSEnabled:     false,
			LogLevel:         "info",
			AccessLogEnabled: true,
			Enabled:          false,
			Services:         []Service{},
			Upstreams:        []Upstream{},
			Routes:           []Route{},
			UDPRoutes:        []UDPRoute{},
			TCPRoutes:        []TCPRoute{},
			ClientSecurity:   defaultClientSecurityConfig(),
		}
		g.refreshClientSecurity()
		g.loadBlockList()
		g.refreshServicesAndRoutes()
	}

	db := g.db()
	if db != nil {
		list := memory.FindAll[*ApiGatewayConfigEntity](db, tableApiGatewayConfig)
		if len(list) > 0 && list[0].ConfigJSON != "" {
			var config GatewayConfig
			if err := json.Unmarshal([]byte(list[0].ConfigJSON), &config); err != nil {
				log.Printf("API Gateway: Error parsing config from memory: %v", err)
				defaultConfig()
				return
			}
			g.config = &config
			migrated := g.migrateConfig(list[0].ConfigJSON)
			pathsRewritten := g.normalizeStoredPaths()
			g.refreshClientSecurity()
			g.loadBlockList()
			g.refreshServicesAndRoutes()
			if migrated || pathsRewritten {
				if err := g.SaveConfig(); err != nil {
					log.Printf("API Gateway: Failed to persist updated config: %v", err)
				} else if migrated {
					log.Printf("API Gateway: Config migrated to version %d", currentConfigVersion)
				}
			}
			return
		}
		defaultConfig()
		return
	}

	// No file fallback: config is only in memory DB
	defaultConfig()
}

const currentConfigVersion = 3

// migrateConfig brings an older GatewayConfig up to currentConfigVersion.
// v0/v1: Routes referenced services directly via service_id. v2 introduces
// Upstream pools; each unique service referenced by an HTTP route becomes
// an auto-upstream "auto-<serviceID>" with a single target.
//
// rawJSON is the original on-disk JSON; we re-decode into a permissive shape
// so legacy "service_id" fields on Route are recoverable even though the Go
// struct no longer has that field.
func (g *Gateway) migrateConfig(rawJSON string) bool {
	if g.config == nil {
		return false
	}
	if g.config.ConfigVersion >= currentConfigVersion {
		return false
	}

	type legacyRoute struct {
		ID         string `json:"id"`
		ServiceID  string `json:"service_id,omitempty"`
		UpstreamID string `json:"upstream_id,omitempty"`
	}
	type legacyLE struct {
		Domains       []string `json:"domains"`
		TunnelDomains []string `json:"tunnel_domains"`
	}
	type legacyShape struct {
		Routes      []legacyRoute `json:"routes"`
		LetsEncrypt *legacyLE     `json:"lets_encrypt"`
	}
	var legacy legacyShape
	if err := json.Unmarshal([]byte(rawJSON), &legacy); err != nil {
		// Refuse to bump ConfigVersion on parse failure: doing so would let
		// SaveConfig later overwrite the original blob and lose the
		// route→service bindings for good. Bail out and let the next boot
		// retry (or a human investigate the malformed config).
		log.Printf("API Gateway: migration aborted, legacy re-parse failed: %v", err)
		return false
	}

	routeServiceID := make(map[string]string)
	for _, lr := range legacy.Routes {
		if lr.ID == "" || lr.UpstreamID != "" {
			continue
		}
		if lr.ServiceID != "" {
			routeServiceID[lr.ID] = lr.ServiceID
		}
	}

	upstreamByService := make(map[string]string)
	for _, up := range g.config.Upstreams {
		if len(up.Targets) == 1 && strings.HasPrefix(up.ID, "auto-") {
			upstreamByService[up.Targets[0].ServiceID] = up.ID
		}
	}

	createdUpstreams := 0
	migratedRoutes := 0
	orphanedRoutes := 0
	for i := range g.config.Routes {
		r := &g.config.Routes[i]
		if r.UpstreamID != "" {
			continue
		}
		serviceID := routeServiceID[r.ID]
		if serviceID == "" {
			orphanedRoutes++
			continue
		}
		upID, ok := upstreamByService[serviceID]
		if !ok {
			upID = "auto-" + serviceID
			name := serviceID
			for _, svc := range g.config.Services {
				if svc.ID == serviceID {
					if svc.Name != "" {
						name = svc.Name
					}
					break
				}
			}
			g.config.Upstreams = append(g.config.Upstreams, Upstream{
				ID:       upID,
				Name:     "auto: " + name,
				Strategy: StrategyRoundRobin,
				Targets:  []UpstreamTarget{{ServiceID: serviceID, Weight: 1}},
				Enabled:  true,
			})
			upstreamByService[serviceID] = upID
			createdUpstreams++
		}
		r.UpstreamID = upID
		migratedRoutes++
	}

	// v3: Let's Encrypt domains are now derived purely from routes. Move any
	// legacy domain list (manual + tunnel) onto the routes serving those hosts
	// by enabling LetsEncrypt on them; the stored domain list is then dropped.
	leRoutes := 0
	if legacy.LetsEncrypt != nil {
		legacyDomains := make(map[string]bool)
		for _, d := range append(legacy.LetsEncrypt.Domains, legacy.LetsEncrypt.TunnelDomains...) {
			if d = strings.TrimSpace(d); d != "" {
				legacyDomains[d] = true
			}
		}
		if len(legacyDomains) > 0 {
			for i := range g.config.Routes {
				r := &g.config.Routes[i]
				for _, h := range r.Hosts {
					if legacyDomains[strings.TrimSpace(h)] {
						r.LetsEncrypt = true
						leRoutes++
						break
					}
				}
			}
		}
	}

	g.config.ConfigVersion = currentConfigVersion
	log.Printf("API Gateway: migration v→%d: %d routes mapped to %d auto-upstream(s); %d route(s) had no service_id and were left empty; %d route(s) marked for Let's Encrypt", currentConfigVersion, migratedRoutes, createdUpstreams, orphanedRoutes, leRoutes)
	return true
}

// normalizeStoredPaths rewrites any in-config absolute paths whose
// docker-environment prefix points at a different host's home (e.g. after a
// cross-machine restore) so they resolve against the running user's
// workDir. Returns true if any field was changed; the caller is expected
// to persist the config in that case.
func (g *Gateway) normalizeStoredPaths() bool {
	if g.config == nil {
		return false
	}
	changed := false
	if v := pathutil.NormalizeWorkDirPath(g.config.TLSCertFile, g.workDir); v != g.config.TLSCertFile {
		g.config.TLSCertFile = v
		changed = true
	}
	if v := pathutil.NormalizeWorkDirPath(g.config.TLSKeyFile, g.workDir); v != g.config.TLSKeyFile {
		g.config.TLSKeyFile = v
		changed = true
	}
	return changed
}

// SaveConfig saves the gateway configuration to memory DB
func (g *Gateway) SaveConfig() error {
	g.mu.RLock()
	defer g.mu.RUnlock()

	return g.saveConfigLocked()
}

// saveConfigLocked saves the configuration to memory DB only (no file).
func (g *Gateway) saveConfigLocked() error {
	data, err := json.Marshal(g.config)
	if err != nil {
		return err
	}

	db := g.db()
	if db == nil {
		return nil
	}
	list := memory.FindAll[*ApiGatewayConfigEntity](db, tableApiGatewayConfig)
	if len(list) > 0 {
		list[0].ConfigJSON = string(data)
		return memory.Update(db, tableApiGatewayConfig, list[0])
	}
	entity := &ApiGatewayConfigEntity{ConfigJSON: string(data)}
	return memory.Create(db, tableApiGatewayConfig, entity)
}

// rebuildServiceIndexLocked rebuilds g.services from g.config.Services. The map
// points into the slice, so it must be rebuilt whenever the slice is appended
// to (may reallocate) or shifted (delete); otherwise entries point at the wrong
// service. Caller must hold g.mu.
func (g *Gateway) rebuildServiceIndexLocked() {
	g.services = make(map[string]*Service, len(g.config.Services))
	for i := range g.config.Services {
		svc := &g.config.Services[i]
		g.services[svc.ID] = svc
	}
}

// refreshServicesAndRoutes refreshes internal maps from config
func (g *Gateway) refreshServicesAndRoutes() {
	g.mu.Lock()
	defer g.mu.Unlock()

	g.rebuildServiceIndexLocked()

	// Rebuild upstreams map. Runtime state (RR counter, in-flight) is kept
	// across reloads so an UpdateConfig that doesn't touch a pool doesn't
	// reset its counters; entries for removed upstreams are pruned below.
	g.upstreams = make(map[string]*Upstream)
	for i := range g.config.Upstreams {
		up := &g.config.Upstreams[i]
		g.upstreams[up.ID] = up
	}
	g.upstreamRuntimeMu.Lock()
	for id := range g.upstreamRuntimes {
		if _, ok := g.upstreams[id]; !ok {
			delete(g.upstreamRuntimes, id)
		}
	}
	g.upstreamRuntimeMu.Unlock()

	// Rebuild routes slice and sort by priority
	g.routes = make([]*Route, len(g.config.Routes))
	for i := range g.config.Routes {
		g.routes[i] = &g.config.Routes[i]
	}
	sort.Slice(g.routes, func(i, j int) bool {
		return g.routes[i].Priority > g.routes[j].Priority
	})

	// Initialize rate limiters
	if g.config.GlobalRateLimit != nil && g.config.GlobalRateLimit.Enabled {
		g.globalLimiter = newRateLimiter(g.config.GlobalRateLimit.Requests, time.Duration(g.config.GlobalRateLimit.Window)*time.Second)
	}

	g.rateLimiter = newRateLimiter(0, 0)
	g.resetRouteRateLimiters()
	if g.config.ClientSecurity != nil {
		setTrustedProxies(g.config.ClientSecurity.TrustedProxies)
	} else {
		setTrustedProxies(nil)
	}

}

// GetConfig returns the current gateway configuration
func (g *Gateway) GetConfig() *GatewayConfig {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.config
}

// GetConfigCopy returns a deep copy of the current config (for building merged config then UpdateConfig).
func (g *Gateway) GetConfigCopy() *GatewayConfig {
	g.mu.RLock()
	defer g.mu.RUnlock()
	if g.config == nil {
		return nil
	}
	data, err := json.Marshal(g.config)
	if err != nil {
		return nil
	}
	var copy GatewayConfig
	if err := json.Unmarshal(data, &copy); err != nil {
		return nil
	}
	return &copy
}

// UpdateConfig updates the gateway configuration
func (g *Gateway) UpdateConfig(config *GatewayConfig) error {
	gatewayLock.Lock()
	defer gatewayLock.Unlock()

	wasRunning := g.running
	if wasRunning {
		if err := g.stopLocked(); err != nil {
			return fmt.Errorf("failed to stop gateway: %w", err)
		}
	}

	g.mu.Lock()
	g.config = config
	g.mu.Unlock()

	g.buildHTTPClient()
	g.refreshServicesAndRoutes()
	g.refreshClientSecurity()

	if err := g.SaveConfig(); err != nil {
		return fmt.Errorf("failed to save config: %w", err)
	}

	// Manage the Let's Encrypt auto-renew scheduler based on the new config.
	// LE account settings (enable/email/auto-renew) are configured via the
	// gateway settings now, so this is where the renewer is started/stopped.
	renewer := GetCertificateRenewer(g)
	if config.LetsEncrypt != nil && config.LetsEncrypt.Enabled && config.LetsEncrypt.AutoRenew {
		renewer.Start()
	} else {
		renewer.Stop()
	}

	if wasRunning && config.Enabled {
		if err := g.startLocked(); err != nil {
			return fmt.Errorf("failed to restart gateway: %w", err)
		}
	}

	return nil
}

// Start starts the API Gateway servers
func (g *Gateway) Start() error {
	gatewayLock.Lock()
	defer gatewayLock.Unlock()

	return g.startLocked()
}

func (g *Gateway) startLocked() error {
	if g.running {
		return fmt.Errorf("gateway is already running")
	}

	g.refreshServicesAndRoutes()
	g.refreshClientSecurity()
	g.stopChan = make(chan struct{})
	if kf := g.config.TLSKeyFile; kf != "" {
		// Keys written by older versions are 0644; tighten them on start.
		if fi, err := os.Stat(kf); err == nil && fi.Mode().Perm()&0077 != 0 {
			_ = os.Chmod(kf, 0600)
		}
	}

	to := g.resolveTimeouts()

	// Create HTTP server
	mux := http.NewServeMux()
	mux.HandleFunc("/", g.handleRequest)

	g.httpServer = newGatewayServer(mux, to, nil)

	// Start HTTP listener
	httpAddr := fmt.Sprintf(":%d", g.config.HTTPPort)
	var err error
	g.httpListener, err = net.Listen("tcp", httpAddr)
	if err != nil {
		return fmt.Errorf("failed to listen on %s: %w", httpAddr, err)
	}

	// Capture server+listener into locals so a concurrent stop (which nils
	// g.httpServer) can't turn this into a nil-pointer Serve panic.
	httpSrv, httpLn := g.httpServer, g.httpListener
	go func() {
		log.Printf("API Gateway: HTTP server listening on %s", httpAddr)
		if err := httpSrv.Serve(httpLn); err != nil && err != http.ErrServerClosed {
			log.Printf("API Gateway: HTTP server error: %v", err)
		}
	}()

	// Start HTTPS if enabled. Use GetCertificate so renewed certs are picked up without restart.
	if g.config.HTTPSEnabled && g.config.TLSCertFile != "" && g.config.TLSKeyFile != "" {
		g.tlsConfig = newServerTLSConfig(func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			g.mu.RLock()
			certFile := g.config.TLSCertFile
			keyFile := g.config.TLSKeyFile
			g.mu.RUnlock()
			if certFile == "" || keyFile == "" {
				return nil, fmt.Errorf("TLS cert/key not configured")
			}
			cert, err := g.certs.get(certFile, keyFile)
			if err != nil {
				log.Printf("API Gateway: TLS certificate load failed (cert=%s): %v", certFile, err)
				return nil, err
			}
			return cert, nil
		})

		g.httpsServer = newGatewayServer(mux, to, g.tlsConfig)

		httpsAddr := fmt.Sprintf(":%d", g.config.HTTPSPort)
		g.httpsListener, err = tls.Listen("tcp", httpsAddr, g.tlsConfig)
		if err != nil {
			log.Printf("API Gateway: Failed to listen on %s: %v", httpsAddr, err)
		} else {
			httpsSrv, httpsLn := g.httpsServer, g.httpsListener
			g.httpsUp.Store(true)
			go func() {
				log.Printf("API Gateway: HTTPS server listening on %s", httpsAddr)
				if err := httpsSrv.Serve(httpsLn); err != nil && err != http.ErrServerClosed {
					log.Printf("API Gateway: HTTPS server error: %v", err)
				}
			}()
		}
	}

	// Start UDP route listeners
	for _, r := range g.config.UDPRoutes {
		if r.Enabled {
			go g.runUDPRoute(r, g.stopChan)
		}
	}

	// Start TCP route listeners
	for _, r := range g.config.TCPRoutes {
		if r.Enabled {
			go g.runTCPRoute(r, g.stopChan)
		}
	}

	// Start health checks
	go g.runHealthChecks()

	g.running = true
	g.mu.Lock()
	g.config.Enabled = true
	g.mu.Unlock()
	g.SaveConfig()

	log.Println("API Gateway: Started successfully")
	return nil
}

// newGatewayServer builds the public HTTP(S) server. Both accept HTTP/2 so
// gRPC works: cleartext via h2c prior knowledge, TLS via ALPN (tlsConfig must
// come from newServerTLSConfig, since the listener is created by tls.Listen and
// http.Server cannot add "h2" to it).
func newGatewayServer(handler http.Handler, to resolvedTimeouts, tlsConfig *tls.Config) *http.Server {
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	if tlsConfig != nil {
		protocols.SetHTTP2(true)
	} else {
		protocols.SetUnencryptedHTTP2(true)
	}
	return &http.Server{
		Handler:      handler,
		TLSConfig:    tlsConfig,
		Protocols:    &protocols,
		ReadTimeout:  to.serverRead,
		WriteTimeout: to.serverWrite,
		IdleTimeout:  to.serverIdle,
	}
}

// newServerTLSConfig returns the gateway's TLS config with ALPN advertising h2.
func newServerTLSConfig(getCertificate func(*tls.ClientHelloInfo) (*tls.Certificate, error)) *tls.Config {
	return &tls.Config{
		MinVersion:     tls.VersionTLS12,
		NextProtos:     []string{"h2", "http/1.1"},
		GetCertificate: getCertificate,
	}
}

// Stop stops the API Gateway servers
func (g *Gateway) Stop() error {
	gatewayLock.Lock()
	defer gatewayLock.Unlock()

	return g.stopLocked()
}

func (g *Gateway) stopLocked() error {
	if !g.running {
		return nil
	}

	close(g.stopChan)

	ctx, cancel := context.WithTimeout(context.Background(), g.resolveTimeouts().shutdown)
	defer cancel()

	if g.httpServer != nil {
		if err := g.httpServer.Shutdown(ctx); err != nil {
			log.Printf("API Gateway: HTTP server shutdown error: %v", err)
		}
		g.httpServer = nil
		g.httpListener = nil
	}

	g.httpsUp.Store(false)
	if g.httpsServer != nil {
		if err := g.httpsServer.Shutdown(ctx); err != nil {
			log.Printf("API Gateway: HTTPS server shutdown error: %v", err)
		}
		g.httpsServer = nil
		g.httpsListener = nil
	}

	g.running = false
	g.mu.Lock()
	g.config.Enabled = false
	g.mu.Unlock()
	g.SaveConfig()

	log.Println("API Gateway: Stopped successfully")
	return nil
}

// IsRunning returns whether the gateway is running
func (g *Gateway) IsRunning() bool {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.running
}

// handleRequest handles incoming HTTP requests
func (g *Gateway) handleRequest(w http.ResponseWriter, r *http.Request) {
	startTime := time.Now()
	grpcReq := isGRPCRequest(r)

	// Bodies are only captured when something consumes them (access log or
	// telemetry). Under memory pressure, stop buffering them for the log: they
	// are the largest per-request allocation and the least essential. gRPC
	// payloads are binary protobuf, so they are only counted, never buffered.
	bodyLimit := maxLoggedBodyBytes
	if memguard.Degraded() || grpcReq || !g.bodiesLogged() {
		bodyLimit = 0
	}

	var reqInfo bodyLogInfo
	var reqCounter *countingReadCloser
	var idle *idleDeadline
	if grpcReq {
		// gRPC streams are long-lived and full duplex: the body must flow through
		// unbuffered. The server-wide deadlines are lifted only once the
		// request has passed the block list, rate limits and route matching
		// (see below): the content type alone is chosen by the client, and
		// lifting them here let anyone hold a connection open forever.
		if r.Body != nil && r.Body != http.NoBody {
			reqCounter = &countingReadCloser{ReadCloser: r.Body}
			r.Body = reqCounter
		}
	} else if isSSERequest(r) {
		// An SSE stream stays open for as long as the upstream keeps pushing
		// events, so the server-wide write deadline must not cut it. Only the
		// write side needs clearing: the client sends nothing after the
		// request, and the response body is never buffered for the log because
		// a stream has no end to log.
		clearWriteDeadline(w)
		bodyLimit = 0
	} else {
		// Everything else (downloads, uploads, plain API calls) gets idle
		// deadlines: the connection lives as long as data keeps flowing.
		to := g.resolveTimeouts()
		idle = newIdleDeadline(w, to.serverRead, to.serverWrite)
	}

	lw := newLoggingResponseWriter(w, bodyLimit)
	lw.idle = idle
	// The request body streams through to the upstream; only its first
	// bodyLimit bytes are kept for the log. Reading it whole first would hold
	// an entire upload in memory and delay the upstream until it finished.
	var reqCapture *capturingBody
	if !grpcReq && r.Body != nil && r.Body != http.NoBody {
		reqCapture = &capturingBody{ReadCloser: r.Body, limit: bodyLimit, idle: idle}
		r.Body = reqCapture
	}
	requestBodyInfo := func() bodyLogInfo {
		if reqCapture != nil {
			return reqCapture.info()
		}
		return reqInfo
	}

	clientIP := getClientIP(r)
	noteProxyCandidate(r)
	trackClient := clientIP != ""
	statusCode := http.StatusOK
	routeID := ""
	routeName := ""
	upstreamID := ""
	serviceID := ""
	serviceName := ""
	matchedRoute := false

	defer func() {
		if trackClient {
			// A scanner hunting for secrets (/.env, /.git/config, *.md) on a
			// host we do serve hits a route and gets a 404 from the upstream,
			// so it never counted toward auto-block. Count such a probe as a
			// miss.
			counted := matchedRoute
			if counted && statusCode == http.StatusNotFound && isProbePath(r.URL.Path) {
				counted = false
			}
			g.trackClientActivity(clientIP, r.URL.Path, routeID, statusCode, counted)
		}
	}()

	if blocked, reason := g.isClientBlocked(clientIP); blocked {
		statusCode = http.StatusForbidden
		message := reason
		if message == "" {
			message = "Client blocked"
		}
		writeGatewayError(lw, grpcReq, statusCode, message)
		g.logRequest(r, clientIP, statusCode, startTime, "", "", "", "", "", true, message, requestBodyInfo(), lw.LogInfo())
		trackClient = false
		return
	}

	// Handle ACME challenges for Let's Encrypt
	if HandleACMEChallenge(lw, r) {
		statusCode = lw.StatusCode()
		g.logRequest(r, clientIP, statusCode, startTime, "", "", "", "", "", true, "", requestBodyInfo(), lw.LogInfo())
		trackClient = false
		return
	}

	g.stats.totalRequests.Add(1)

	// Check global rate limit
	if g.globalLimiter != nil {
		if !g.checkRateLimit(g.globalLimiter, clientIP) {
			g.recordError()
			g.recordRateLimited()
			statusCode = http.StatusTooManyRequests
			writeGatewayError(lw, grpcReq, statusCode, "Rate limit exceeded")
			g.logRequest(r, clientIP, statusCode, startTime, "", "", "", "", "", true, "rate limit exceeded", requestBodyInfo(), lw.LogInfo())
			return
		}
	}

	// Find matching route
	route := g.matchRoute(r)
	if route == nil {
		g.recordError()
		statusCode = http.StatusNotFound
		writeGatewayError(lw, grpcReq, statusCode, "Not Found")
		g.logRequest(r, clientIP, statusCode, startTime, "", "", "", "", "", true, "no matching route", requestBodyInfo(), lw.LogInfo())
		return
	}
	matchedRoute = true
	routeID = route.ID
	routeName = route.Name
	if grpcReq && r.ProtoMajor >= 2 {
		// A real gRPC call (HTTP/2) on a known route: its own deadline comes
		// from grpc-timeout, so the server-wide read/write deadlines must not
		// cut the stream.
		rc := http.NewResponseController(w)
		_ = rc.SetReadDeadline(time.Time{})
		_ = rc.SetWriteDeadline(time.Time{})
	}
	upstreamID = route.UpstreamID

	// OPTIONS preflight: respond with route CORS headers and 204 without proxying
	if r.Method == http.MethodOptions && route.CORS != nil && route.CORS.Enabled {
		applyCORSHeaders(lw.Header(), r.Header.Get("Origin"), route.CORS)
		lw.WriteHeader(http.StatusNoContent)
		g.logRequest(r, clientIP, http.StatusNoContent, startTime, routeID, routeName, upstreamID, "", "", g.isRouteObservabilityEnabled(route), "", requestBodyInfo(), lw.LogInfo())
		return
	}

	routeObservability := g.isRouteObservabilityEnabled(route)

	// Plain HTTP for a host the certificate covers goes to HTTPS, so passwords
	// and tokens never cross the network unencrypted; HTTPS answers pin that
	// with HSTS. Routes can opt out (AllowPlainHTTP).
	if !route.AllowPlainHTTP && !grpcReq {
		if r.TLS == nil {
			if target, ok := g.httpsRedirectURL(r); ok {
				statusCode = http.StatusPermanentRedirect
				http.Redirect(lw, r, target, statusCode)
				g.logRequest(r, clientIP, statusCode, startTime, routeID, routeName, upstreamID, "", "", routeObservability, "redirected to https", requestBodyInfo(), lw.LogInfo())
				return
			}
		} else {
			lw.Header().Set("Strict-Transport-Security", hstsValue)
		}
	}

	// Check route-level rate limit
	if route.RateLimitEnabled && route.RateLimitRequests > 0 {
		if !g.checkRateLimit(g.routeRateLimiter(route), clientIP) {
			g.recordError()
			g.recordRateLimited()
			statusCode = http.StatusTooManyRequests
			writeGatewayError(lw, grpcReq, statusCode, "Rate limit exceeded")
			g.logRequest(r, clientIP, statusCode, startTime, routeID, routeName, upstreamID, "", "", routeObservability, "rate limit exceeded", requestBodyInfo(), lw.LogInfo())
			return
		}
	}

	// Client IP allowlist (e.g. a tunnel port opened only for its owner).
	if !clientIPAllowed(route.AllowedClientIPs, clientIP) {
		g.recordError()
		statusCode = http.StatusForbidden
		writeGatewayError(lw, grpcReq, statusCode, "Forbidden")
		g.logRequest(r, clientIP, statusCode, startTime, routeID, routeName, upstreamID, "", "", routeObservability, "client ip not allowed", requestBodyInfo(), lw.LogInfo())
		return
	}

	// Check authentication if required
	if route.AuthRequired {
		allowed, challenge := g.checkAuth(r, route)
		if !allowed {
			g.recordError()
			statusCode = http.StatusUnauthorized
			if challenge != "" {
				lw.Header().Set("WWW-Authenticate", challenge)
			}
			writeGatewayError(lw, grpcReq, statusCode, "Unauthorized")
			g.logRequest(r, clientIP, statusCode, startTime, routeID, routeName, upstreamID, "", "", routeObservability, "authentication failed", requestBodyInfo(), lw.LogInfo())
			return
		}
	}

	// Resolve a healthy backend through the upstream load balancer.
	service, upstream, release, pickErr := g.pickBackend(route, r, clientIP)
	defer release()
	if pickErr != nil {
		g.recordError()
		statusCode = http.StatusServiceUnavailable
		writeGatewayError(lw, grpcReq, statusCode, "Service Unavailable")
		g.logRequest(r, clientIP, statusCode, startTime, routeID, routeName, upstreamID, "", "", routeObservability, pickErr.Error(), requestBodyInfo(), lw.LogInfo())
		return
	}
	serviceID = service.ID
	serviceName = service.Name

	// Refresh sticky-cookie binding before proxying (no-op for non-cookie modes).
	applyStickyCookie(lw, upstream, serviceID)

	svcStats := g.stats.service(service.ID)
	svcStats.requests.Add(1)

	// Proxy the request
	err := g.proxyRequest(lw, r, route, service, grpcReq, clientIP)
	statusCode = lw.StatusCode()
	if reqCounter != nil {
		n := reqCounter.n.Load()
		reqInfo = bodyLogInfo{size: n, truncated: n > 0}
	}
	errMsg := ""
	if err != nil {
		g.recordServiceError(serviceID)
		errMsg = err.Error()
	} else if grpcReq {
		// gRPC failures arrive as HTTP 200 with a non-zero grpc-status trailer.
		if code, msg, ok := responseGRPCStatus(lw.Header()); ok && code != grpcCodeOK {
			errMsg = grpcStatusError(code, msg)
			if isGRPCServerFailure(code) {
				g.recordServiceError(serviceID)
			}
		}
	}
	g.logRequest(r, clientIP, statusCode, startTime, routeID, routeName, upstreamID, serviceID, serviceName, routeObservability, errMsg, requestBodyInfo(), lw.LogInfo())

	// Record latency
	latency := time.Since(startTime).Milliseconds()
	g.stats.totalLatency.Add(latency)
	svcStats.totalLatency.Add(latency)
}

// matchRoute finds the first matching route for the request
//
// There is deliberately no match cache: route tables are small, a full scan is
// a few hundred nanoseconds, and a cache keyed by the full path misses on every
// distinct REST path (/users/1, /users/2, ...) while serializing on its lock.
func (g *Gateway) matchRoute(r *http.Request) *Route {
	g.mu.RLock()
	defer g.mu.RUnlock()

	requestHost := normalizeHost(r.Host)
	var bestRoute *Route
	bestPathScore := -1

	for _, route := range g.routes {
		if !route.Enabled {
			continue
		}

		// Check methods
		if len(route.Methods) > 0 {
			methodMatch := false
			for _, m := range route.Methods {
				if strings.EqualFold(m, r.Method) {
					methodMatch = true
					break
				}
			}
			if !methodMatch {
				continue
			}
		}

		// Check hosts
		if len(route.Hosts) > 0 {
			hostMatch := false
			for _, h := range route.Hosts {
				if matchWildcard(h, requestHost) {
					hostMatch = true
					break
				}
			}
			if !hostMatch {
				continue
			}
		}

		// Check paths and compute specificity score
		score := pathMatchScore(route.Paths, r.URL.Path)
		if score < 0 {
			continue
		}

		// Check required headers
		if len(route.Headers) > 0 {
			headersMatch := true
			for key, value := range route.Headers {
				if r.Header.Get(key) != value {
					headersMatch = false
					break
				}
			}
			if !headersMatch {
				continue
			}
		}

		// Select the most specific match, falling back to priority order
		if bestRoute == nil || route.Priority > bestRoute.Priority || (route.Priority == bestRoute.Priority && score > bestPathScore) {
			bestRoute = route
			bestPathScore = score
		}
	}

	return bestRoute
}

// matchPath checks if a request path matches a route path pattern
func matchPath(pattern, path string) bool {
	// Exact match
	if pattern == path {
		return true
	}

	// Prefix match (pattern ends with *)
	if strings.HasSuffix(pattern, "*") {
		prefix := strings.TrimSuffix(pattern, "*")
		return strings.HasPrefix(path, prefix)
	}

	// Prefix match (pattern ends with /)
	if strings.HasSuffix(pattern, "/") {
		return strings.HasPrefix(path, pattern)
	}

	// Check if path starts with pattern
	return strings.HasPrefix(path, pattern+"/") || path == pattern
}

func normalizeHost(host string) string {
	if idx := strings.Index(host, ":"); idx != -1 {
		return host[:idx]
	}
	return host
}

// pathMatchScore returns the highest specificity score for the provided patterns
// or -1 if none of the patterns match the incoming path.
func pathMatchScore(patterns []string, requestPath string) int {
	best := -1
	for _, p := range patterns {
		if matchPath(p, requestPath) {
			score := pathSpecificity(p)
			if score > best {
				best = score
			}
		}
	}
	return best
}

// pathSpecificity approximates how "specific" a route path is so more detailed
// definitions (like /api/users) win over generic ones (like /).
func pathSpecificity(pattern string) int {
	clean := strings.TrimSuffix(pattern, "*")
	if clean == "" {
		clean = pattern
	}
	score := len(clean)
	if !strings.HasSuffix(pattern, "*") {
		// Reward exact/prefix matches without wildcards so they outrank catch-alls.
		score += 10
	}
	return score
}

// matchWildcard matches a host pattern with wildcards
// (case-insensitively: DNS names are not case-sensitive).
func matchWildcard(pattern, value string) bool {
	if pattern == "*" {
		return true
	}
	if strings.HasPrefix(pattern, "*.") {
		suffix := pattern[1:] // e.g., ".example.com"
		if len(value) > len(suffix) && strings.EqualFold(value[len(value)-len(suffix):], suffix) {
			return true
		}
		return strings.EqualFold(value, pattern[2:])
	}
	return strings.EqualFold(pattern, value)
}

// applyCORSHeaders sets CORS response headers on the given header map.
// origin is the request's Origin header; if empty, Allow-Origin may still be set to *.
func applyCORSHeaders(h http.Header, origin string, cors *CORSConfig) {
	if cors == nil || !cors.Enabled {
		return
	}
	allowOrigin := ""
	for _, o := range cors.AllowOrigins {
		if o == "*" {
			if !cors.AllowCredentials {
				allowOrigin = "*"
			}
			break
		}
		if origin != "" && (o == origin || matchWildcard(o, origin)) {
			allowOrigin = origin
			break
		}
	}
	if allowOrigin != "" {
		h.Set("Access-Control-Allow-Origin", allowOrigin)
	}
	if len(cors.AllowMethods) > 0 {
		h.Set("Access-Control-Allow-Methods", strings.Join(cors.AllowMethods, ", "))
	}
	if len(cors.AllowHeaders) > 0 {
		h.Set("Access-Control-Allow-Headers", strings.Join(cors.AllowHeaders, ", "))
	}
	if len(cors.ExposeHeaders) > 0 {
		h.Set("Access-Control-Expose-Headers", strings.Join(cors.ExposeHeaders, ", "))
	}
	if cors.AllowCredentials {
		h.Set("Access-Control-Allow-Credentials", "true")
	}
	if cors.MaxAge > 0 {
		h.Set("Access-Control-Max-Age", fmt.Sprintf("%d", cors.MaxAge))
	}
}

// applyResponseHeaders adds custom response headers to the given header map.
func applyResponseHeaders(h http.Header, headers map[string]string) {
	for k, v := range headers {
		h.Set(k, v)
	}
}

// proxyRequest forwards the request to the upstream service
func (g *Gateway) proxyRequest(w http.ResponseWriter, r *http.Request, route *Route, service *Service, grpcReq bool, clientIP string) error {
	// Build target URL (no parsing needed: every part is already known).
	target := &url.URL{
		Scheme: upstreamScheme(service.Protocol),
		Host:   net.JoinHostPort(service.Host, strconv.Itoa(service.Port)),
	}

	// The Director below sets everything, so a bare ReverseProxy suffices;
	// copy buffers come from a shared pool instead of 32 KB per response.
	proxy := &httputil.ReverseProxy{
		Transport:  g.upstreamTransport(service.Protocol, grpcReq),
		BufferPool: sharedProxyBuffers,
	}
	if grpcReq {
		// Stream every message to the client as soon as it arrives.
		proxy.FlushInterval = -1
	}

	// Resolve effective request timeout: route → service → global default.
	// Skip long-lived streams (WebSocket upgrades, SSE), which have no
	// meaningful overall duration. gRPC calls may be endless streams too, so
	// they only honor the client's grpc-timeout instead of the configured
	// HTTP timeouts.
	requestTimeout := time.Duration(0)
	switch {
	case grpcReq:
		if d, ok := parseGRPCTimeout(r.Header.Get("Grpc-Timeout")); ok {
			requestTimeout = d
		}
	case route.Timeout > 0:
		requestTimeout = time.Duration(route.Timeout) * time.Second
	case service.Timeout > 0:
		requestTimeout = time.Duration(service.Timeout) * time.Second
	default:
		requestTimeout = g.resolveTimeouts().request
	}
	longLived := strings.EqualFold(r.Header.Get("Connection"), "upgrade") || isSSERequest(r)
	if requestTimeout > 0 && !longLived {
		ctx, cancel := context.WithTimeout(r.Context(), requestTimeout)
		defer cancel()
		r = r.WithContext(ctx)
	}

	// Determine the incoming protocol
	incomingProto := "http"
	if r.TLS != nil {
		incomingProto = "https"
	}

	// Modify the request
	proxy.Director = func(req *http.Request) {
		req.URL.Scheme = target.Scheme
		req.URL.Host = target.Host

		// Handle path transformation. gRPC servers dispatch on the exact
		// "/package.Service/Method" path, so it is never rewritten.
		originalPath := req.URL.Path
		if route.StripPath && !grpcReq {
			for _, p := range route.Paths {
				stripped := strings.TrimSuffix(p, "*")
				stripped = strings.TrimSuffix(stripped, "/")
				if strings.HasPrefix(originalPath, stripped) {
					originalPath = strings.TrimPrefix(originalPath, stripped)
					if originalPath == "" {
						originalPath = "/"
					}
					break
				}
			}
		}

		if service.Path != "" && !grpcReq {
			req.URL.Path = strings.TrimSuffix(service.Path, "/") + originalPath
		} else {
			req.URL.Path = originalPath
		}

		// Set host header
		targetHost := target.Host
		if route.HostRewrite != "" {
			targetHost = route.HostRewrite
		}
		if !route.PreserveHost {
			req.Host = targetHost
		}

		// Add service headers
		for key, value := range service.Headers {
			req.Header.Set(key, value)
		}

		// Add X-Forwarded headers
		if clientIP != "" {
			req.Header.Set("X-Forwarded-For", clientIP)
		}
		req.Header.Set("X-Forwarded-Proto", incomingProto)
		req.Header.Set("X-Forwarded-Host", r.Host)
	}

	var proxyErr error
	proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		proxyErr = fmt.Errorf("proxy error: %w", err)
		if errors.Is(err, context.DeadlineExceeded) {
			writeGatewayError(w, grpcReq, http.StatusGatewayTimeout, "Gateway Timeout")
			return
		}
		writeGatewayError(w, grpcReq, http.StatusBadGateway, "Bad Gateway")
	}

	// Add route CORS and response headers to every proxied response (including WebSocket 101 upgrade)
	origin := r.Header.Get("Origin")
	corsCfg := route.CORS
	respHeaders := route.ResponseHeaders
	proxy.ModifyResponse = func(resp *http.Response) error {
		applyCORSHeaders(resp.Header, origin, corsCfg)
		applyResponseHeaders(resp.Header, respHeaders)
		if grpcReq {
			announceGRPCTrailers(resp)
		}
		if isSSEResponse(resp) {
			// A client that omitted Accept: text/event-stream is only
			// recognizable here, before the first event reaches it. The
			// configured request timeout is already armed at this point and
			// cannot be disarmed, so such a client still gets cut by a route
			// or service timeout if one is set.
			clearWriteDeadline(w)
		}
		return nil
	}

	proxy.ServeHTTP(w, r)
	return proxyErr
}

// checkRateLimit checks if a client has exceeded the rate limit
func (g *Gateway) checkRateLimit(limiter *rateLimiter, clientIP string) bool {
	return limiter.allow(clientIP)
}

// checkAuth verifies authentication for the request.
// Returns (allowed, wwwAuthenticate) — when allowed=false, wwwAuthenticate (if non-empty)
// should be set on the 401 response so browsers prompt natively for basic auth.
func (g *Gateway) checkAuth(r *http.Request, route *Route) (bool, string) {
	switch route.AuthType {
	case "basic":
		realm := route.BasicAuthRealm
		if realm == "" {
			realm = "Restricted"
		}
		challenge := fmt.Sprintf(`Basic realm=%q, charset="UTF-8"`, realm)

		if len(route.BasicAuthUsers) == 0 {
			return false, challenge
		}
		username, password, ok := r.BasicAuth()
		if !ok || username == "" || password == "" {
			return false, challenge
		}
		for _, u := range route.BasicAuthUsers {
			if subtleConstEq(u.Username, username) && u.PasswordHash != "" {
				key := basicAuthKey(route.ID, u.Username, u.PasswordHash, password)
				if basicAuthOK.hit(key) {
					return true, ""
				}
				if bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(password)) == nil {
					basicAuthOK.store(key)
					return true, ""
				}
			}
		}
		return false, challenge

	case "jwt":
		challenge := `Bearer realm="api"`
		if route.JWT == nil || route.JWT.Secret == "" {
			return false, `Bearer error="invalid_request", error_description="jwt not configured"`
		}
		authHeader := r.Header.Get("Authorization")
		if authHeader == "" || !strings.HasPrefix(authHeader, "Bearer ") {
			return false, challenge
		}
		raw := strings.TrimSpace(strings.TrimPrefix(authHeader, "Bearer "))
		if raw == "" {
			return false, challenge
		}
		secret := []byte(route.JWT.Secret)
		parsed, err := jwt.Parse(raw, func(t *jwt.Token) (interface{}, error) {
			if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
				return nil, fmt.Errorf("unexpected signing method: %v", t.Header["alg"])
			}
			return secret, nil
		}, jwt.WithValidMethods([]string{"HS256", "HS384", "HS512"}))
		if err != nil || parsed == nil || !parsed.Valid {
			return false, `Bearer error="invalid_token"`
		}
		claims, ok := parsed.Claims.(jwt.MapClaims)
		if !ok {
			return false, `Bearer error="invalid_token"`
		}
		if iss := strings.TrimSpace(route.JWT.Issuer); iss != "" {
			if got, _ := claims["iss"].(string); got != iss {
				return false, `Bearer error="invalid_token", error_description="issuer mismatch"`
			}
		}
		if aud := strings.TrimSpace(route.JWT.Audience); aud != "" {
			if !claimAudMatches(claims["aud"], aud) {
				return false, `Bearer error="invalid_token", error_description="audience mismatch"`
			}
		}
		return true, ""

	case "header":
		if len(route.AuthHeaders) == 0 {
			return false, ""
		}
		for _, h := range route.AuthHeaders {
			key := strings.TrimSpace(h.Key)
			if key == "" {
				continue
			}
			got := r.Header.Get(key)
			if h.Value == "" {
				if got == "" {
					return false, ""
				}
				continue
			}
			if got != h.Value {
				return false, ""
			}
		}
		return true, ""

	default:
		return true, ""
	}
}

// subtleConstEq compares two strings in constant time to avoid leaking length-prefix info via timing.
func subtleConstEq(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	var v byte
	for i := 0; i < len(a); i++ {
		v |= a[i] ^ b[i]
	}
	return v == 0
}

// claimAudMatches checks whether the JWT "aud" claim (string or []string) contains the expected value.
func claimAudMatches(raw interface{}, expected string) bool {
	switch v := raw.(type) {
	case string:
		return v == expected
	case []interface{}:
		for _, item := range v {
			if s, ok := item.(string); ok && s == expected {
				return true
			}
		}
	}
	return false
}

// runHealthChecks wakes every healthCheckTickResolution and dispatches a check
// for each service whose own HealthCheck.Interval has elapsed since its last run.
func (g *Gateway) runHealthChecks() {
	ticker := time.NewTicker(healthCheckTickResolution)
	defer ticker.Stop()

	for {
		select {
		case <-g.stopChan:
			return
		case now := <-ticker.C:
			g.checkAllServices(now)
		}
	}
}

// healthCheckInterval resolves a service's effective check interval, falling back
// to the default when unset and clamping to the minimum.
func healthCheckInterval(hc *HealthCheck) time.Duration {
	if hc == nil || hc.Interval <= 0 {
		return defaultHealthCheckInterval
	}
	interval := time.Duration(hc.Interval) * time.Second
	if interval < minHealthCheckInterval {
		return minHealthCheckInterval
	}
	return interval
}

// checkAllServices dispatches health checks for every enabled service that is due,
// based on its per-service interval and the time of its last dispatch.
func (g *Gateway) checkAllServices(now time.Time) {
	g.mu.Lock()
	services := make([]*Service, 0, len(g.services))
	for id, svc := range g.services {
		if !svc.Enabled || svc.HealthCheck == nil {
			continue
		}
		last, seen := g.lastHealthCheck[id]
		if seen && now.Sub(last) < healthCheckInterval(svc.HealthCheck) {
			continue
		}
		g.lastHealthCheck[id] = now
		// Snapshot: the goroutine runs without g.mu, while *svc lives in
		// g.config.Services and may be overwritten by Update/DeleteService.
		snapshot := *svc
		hc := *svc.HealthCheck
		snapshot.HealthCheck = &hc
		services = append(services, &snapshot)
	}
	g.mu.Unlock()

	for _, svc := range services {
		go g.checkServiceHealth(svc)
	}
}

// checkServiceHealth performs a health check on a single service
func (g *Gateway) checkServiceHealth(service *Service) {
	timeout := time.Duration(service.HealthCheck.Timeout) * time.Second
	if timeout == 0 {
		timeout = g.resolveTimeouts().healthCheck
	}

	startTime := time.Now()
	healthy, note := g.probeServiceHealth(service, timeout)
	responseTime := time.Since(startTime).Milliseconds()

	g.mu.Lock()
	defer g.mu.Unlock()

	// Service was deleted while the probe was in flight; don't resurrect its health entry.
	if _, ok := g.services[service.ID]; !ok {
		return
	}

	if g.serviceHealth[service.ID] == nil {
		g.serviceHealth[service.ID] = &ServiceHealth{
			ServiceID: service.ID,
			Healthy:   true,
		}
	}

	health := g.serviceHealth[service.ID]
	health.LastCheck = time.Now()
	health.ResponseTime = responseTime
	health.LastError = note

	if !healthy {
		health.FailureCount++
		health.SuccessCount = 0
		if health.FailureCount >= service.HealthCheck.UnhealthyThreshold {
			health.Healthy = false
		}
		return
	}
	health.SuccessCount++
	health.FailureCount = 0
	if health.SuccessCount >= service.HealthCheck.HealthyThreshold {
		health.Healthy = true
	}
}

// probeServiceHealth runs one health probe. note is recorded as LastError; it
// may be set even when healthy (e.g. reachable but answering a client error).
func (g *Gateway) probeServiceHealth(service *Service, timeout time.Duration) (healthy bool, note string) {
	baseURL := fmt.Sprintf("%s://%s:%d", upstreamScheme(service.Protocol), service.Host, service.Port)

	if isGRPCProtocol(service.Protocol) {
		client := &http.Client{Transport: g.upstreamTransport(service.Protocol, true), Timeout: timeout}
		err := probeGRPCHealth(context.Background(), client, baseURL, grpcHealthServiceName(service.HealthCheck.Path))
		switch {
		case err == nil:
			return true, ""
		case errors.Is(err, errGRPCHealthUnimplemented):
			// Reachable but without grpc.health.v1 — same stance as an HTTP 4xx.
			return true, err.Error()
		default:
			return false, err.Error()
		}
	}

	client := &http.Client{Timeout: timeout}
	resp, err := client.Get(baseURL + service.HealthCheck.Path)
	if err != nil {
		return false, err.Error()
	}
	resp.Body.Close()
	switch {
	case resp.StatusCode >= 500:
		return false, fmt.Sprintf("HTTP %d", resp.StatusCode)
	case resp.StatusCode >= 400:
		// Client errors still prove the service is reachable, so treat them as successes
		return true, fmt.Sprintf("HTTP %d (client error)", resp.StatusCode)
	default:
		return true, ""
	}
}

// logRequest logs an access log entry
func (g *Gateway) logRequest(r *http.Request, clientIP string, statusCode int, startTime time.Time, routeID, routeName, upstreamID, serviceID, serviceName string, allowTelemetry bool, errMsg string, reqInfo bodyLogInfo, respInfo bodyLogInfo) {
	accessLogOn := g.config.AccessLogEnabled
	telemetryOn := allowTelemetry && g.config.Observability != nil && g.config.Observability.Enabled
	if !accessLogOn && !telemetryOn {
		return // nobody consumes the entry
	}
	logEntry := RequestLog{
		Timestamp:             startTime,
		Method:                r.Method,
		Path:                  r.URL.Path,
		Host:                  r.Host,
		RemoteAddr:            clientIP,
		RouteID:               routeID,
		RouteName:             routeName,
		UpstreamID:            upstreamID,
		ServiceID:             serviceID,
		ServiceName:           serviceName,
		StatusCode:            statusCode,
		Duration:              time.Since(startTime).Milliseconds(),
		BytesSent:             respInfo.size,
		BytesReceived:         reqInfo.size,
		RequestBody:           reqInfo.body,
		ResponseBody:          respInfo.body,
		RequestBodyTruncated:  reqInfo.truncated,
		ResponseBodyTruncated: respInfo.truncated,
		UserAgent:             r.UserAgent(),
		Error:                 errMsg,
	}

	if accessLogOn {
		writeAccessLog(logEntry)
	}
	if telemetryOn {
		GetTelemetryExporter().Record(logEntry)
	}
}

func (g *Gateway) isRouteObservabilityEnabled(route *Route) bool {
	if route == nil || route.ObservabilityEnabled == nil {
		return true
	}
	return *route.ObservabilityEnabled
}

// recordError increments the error counter
func (g *Gateway) recordError() {
	g.stats.totalErrors.Add(1)
}

// recordServiceError increments the service error counter
func (g *Gateway) recordServiceError(serviceID string) {
	if serviceID != "" {
		g.stats.service(serviceID).errors.Add(1)
	}
	g.stats.totalErrors.Add(1)
}

// recordRateLimited increments the rate limited counter
func (g *Gateway) recordRateLimited() {
	g.stats.rateLimited.Add(1)
}

func (g *Gateway) getClientSecurityConfig() *ClientSecurityConfig {
	g.mu.RLock()
	defer g.mu.RUnlock()
	if g.config == nil {
		return nil
	}
	if g.config.ClientSecurity == nil {
		return nil
	}
	cfg := *g.config.ClientSecurity
	return &cfg
}

// clientTrackingSettings is the subset of ClientSecurityConfig the request
// path needs, returned by value so reading it allocates nothing.
type clientTrackingSettings struct {
	enabled           bool
	autoBlock         bool
	noRouteThreshold  int
	autoBlockDuration time.Duration
}

func (g *Gateway) trackingSettings() clientTrackingSettings {
	g.mu.RLock()
	defer g.mu.RUnlock()
	if g.config == nil || g.config.ClientSecurity == nil {
		return clientTrackingSettings{}
	}
	cs := g.config.ClientSecurity
	d := defaultAutoBlockDuration
	if cs.AutoBlockDurationSec > 0 {
		d = time.Duration(cs.AutoBlockDurationSec) * time.Second
	}
	return clientTrackingSettings{
		enabled:           cs.TrackingEnabled,
		autoBlock:         cs.AutoBlockEnabled,
		noRouteThreshold:  cs.NoRouteThreshold,
		autoBlockDuration: d,
	}
}

// trackClientActivity updates the per-IP counters. A known client is updated
// under the table's read lock plus its own mutex, so requests from different
// clients don't serialize; the table's write lock is only taken to add a new
// client or to apply an auto-block (block state is read lock-free-ish by
// isClientBlocked, so it must change under the write lock). Readers of the
// counters (top clients, trimming) hold the write lock, which excludes every
// in-progress update.
func (g *Gateway) trackClientActivity(ip, path, routeID string, statusCode int, matchedRoute bool) {
	cfg := g.trackingSettings()
	if !cfg.enabled || ip == "" {
		return
	}
	now := time.Now()

	g.clientStatsMu.RLock()
	if tracker, ok := g.clientStats[ip]; ok {
		tracker.mu.Lock()
		tracker.requests++
		tracker.lastSeen = now
		if tracker.lastPath != path {
			tracker.lastPath = path
		}
		tracker.lastRouteID = routeID
		tracker.lastStatus = statusCode
		needBlock := false
		if matchedRoute {
			tracker.consecutiveMisses = 0
		} else {
			tracker.consecutiveMisses++
			tracker.totalMisses++
			needBlock = cfg.autoBlock && cfg.noRouteThreshold > 0 && tracker.consecutiveMisses >= cfg.noRouteThreshold
		}
		tracker.mu.Unlock()
		g.clientStatsMu.RUnlock()
		if needBlock {
			g.applyAutoBlock(ip, cfg)
		}
		return
	}
	g.clientStatsMu.RUnlock()

	g.clientStatsMu.Lock()
	tracker := g.getOrCreateClientTrackerLocked(ip)
	tracker.requests++
	tracker.lastSeen = now
	tracker.lastPath = path
	tracker.lastRouteID = routeID
	tracker.lastStatus = statusCode
	if matchedRoute {
		tracker.consecutiveMisses = 0
	} else {
		tracker.consecutiveMisses++
		tracker.totalMisses++
	}
	needBlock := !matchedRoute && cfg.autoBlock && cfg.noRouteThreshold > 0 && tracker.consecutiveMisses >= cfg.noRouteThreshold
	g.clientStatsMu.Unlock()
	if needBlock {
		g.applyAutoBlock(ip, cfg)
	}
}

// applyAutoBlock blocks ip under the write lock once it crossed the
// no-route threshold (re-checked there, since other requests may race).
func (g *Gateway) applyAutoBlock(ip string, cfg clientTrackingSettings) {
	if isSelfAddress(ip) {
		return
	}
	g.clientStatsMu.Lock()
	tracker, ok := g.clientStats[ip]
	if !ok || tracker.consecutiveMisses < cfg.noRouteThreshold {
		g.clientStatsMu.Unlock()
		return
	}
	reason := fmt.Sprintf("blocked after %d unmatched requests", tracker.consecutiveMisses)
	blocked := g.autoBlockClientLocked(tracker, cfg.autoBlockDuration, reason)
	g.clientStatsMu.Unlock()
	if blocked {
		log.Printf("API Gateway: Auto-blocked client %s (%s)", ip, reason)
	}
}

func (g *Gateway) getOrCreateClientTrackerLocked(ip string) *clientStatsTracker {
	if tracker, ok := g.clientStats[ip]; ok {
		return tracker
	}
	if g.clientStatsLimit > 0 && len(g.clientStats) >= g.clientStatsLimit {
		g.evictOldestClientsLocked()
	}
	tracker := &clientStatsTracker{ip: ip}
	g.clientStats[ip] = tracker
	return tracker
}

// evictOldestClientsLocked frees room in a full client table by dropping the
// least recently seen tenth of it in one pass. Evicting a single entry per
// insert meant a full scan on every request from a new IP once the table was
// full — exactly the situation a scanner hitting from many addresses creates.
// Blocked clients are kept: their block must outlive the eviction.
func (g *Gateway) evictOldestClientsLocked() {
	n := len(g.clientStats) / 10
	if n < 1 {
		n = 1
	}
	type entry struct {
		ip       string
		lastSeen time.Time
	}
	now := time.Now()
	candidates := make([]entry, 0, len(g.clientStats))
	for ip, tracker := range g.clientStats {
		if tracker.manualBlocked || tracker.blockedUntil.After(now) {
			continue
		}
		candidates = append(candidates, entry{ip: ip, lastSeen: tracker.lastSeen})
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].lastSeen.Before(candidates[j].lastSeen) })
	if n > len(candidates) {
		n = len(candidates)
	}
	for _, e := range candidates[:n] {
		delete(g.clientStats, e.ip)
	}
}

func (g *Gateway) autoBlockClientLocked(tracker *clientStatsTracker, duration time.Duration, reason string) bool {
	now := time.Now()
	if tracker.manualBlocked {
		return false
	}
	if !tracker.blockedUntil.IsZero() && tracker.blockedUntil.After(now) {
		return false
	}
	if duration <= 0 {
		duration = defaultAutoBlockDuration
	}
	tracker.blockedAt = now
	tracker.blockedUntil = now.Add(duration)
	tracker.blockReason = reason
	tracker.consecutiveMisses = 0
	return true
}

func (g *Gateway) isClientBlocked(ip string) (bool, string) {
	if ip == "" {
		return false, ""
	}
	// Fast path under the read lock: nearly every client has no block state,
	// so concurrent requests don't serialize here.
	g.clientStatsMu.RLock()
	tracker, ok := g.clientStats[ip]
	clean := !ok || (!tracker.manualBlocked && tracker.blockedUntil.IsZero())
	g.clientStatsMu.RUnlock()
	if clean {
		return false, ""
	}

	g.clientStatsMu.Lock()
	defer g.clientStatsMu.Unlock()
	tracker, ok = g.clientStats[ip]
	if !ok {
		return false, ""
	}
	now := time.Now()
	if tracker.manualBlocked {
		if tracker.blockedUntil.IsZero() || tracker.blockedUntil.After(now) {
			return true, tracker.blockReason
		}
		tracker.manualBlocked = false
		if tracker.blockedUntil.Before(now) {
			tracker.blockedUntil = time.Time{}
		}
		tracker.blockReason = ""
	}
	if !tracker.blockedUntil.IsZero() && tracker.blockedUntil.After(now) {
		return true, tracker.blockReason
	}
	if !tracker.blockedUntil.IsZero() && tracker.blockedUntil.Before(now) {
		tracker.blockedUntil = time.Time{}
		tracker.blockReason = ""
	}
	return false, ""
}

func (g *Gateway) ManualBlockClient(ip string, duration time.Duration, reason string) error {
	if ip == "" {
		return fmt.Errorf("ip is required")
	}
	blockedAt := time.Now()
	expiresAt := ""
	if duration > 0 {
		expiresAt = blockedAt.Add(duration).Format(time.RFC3339)
	}
	entry := ManualBlockConfig{
		IP:        ip,
		Reason:    reason,
		BlockedAt: blockedAt.Format(time.RFC3339),
		ExpiresAt: expiresAt,
	}
	g.mu.Lock()
	g.ensureClientSecurityDefaultsLocked()
	cfg := g.config.ClientSecurity
	filtered := make([]ManualBlockConfig, 0, len(cfg.ManualBlocks))
	for _, mb := range cfg.ManualBlocks {
		if mb.IP != ip {
			filtered = append(filtered, mb)
		}
	}
	cfg.ManualBlocks = append(filtered, entry)
	err := g.saveConfigLocked()
	g.mu.Unlock()
	if err != nil {
		return err
	}
	g.applyManualBlocks()
	return nil
}

func (g *Gateway) ManualUnblockClient(ip string) error {
	if ip == "" {
		return fmt.Errorf("ip is required")
	}
	g.mu.Lock()
	if g.config == nil || g.config.ClientSecurity == nil {
		g.mu.Unlock()
		return fmt.Errorf("client security not configured")
	}
	cfg := g.config.ClientSecurity
	changed := false
	filtered := make([]ManualBlockConfig, 0, len(cfg.ManualBlocks))
	for _, mb := range cfg.ManualBlocks {
		if mb.IP == ip {
			changed = true
			continue
		}
		filtered = append(filtered, mb)
	}
	cfg.ManualBlocks = filtered
	var err error
	if changed {
		err = g.saveConfigLocked()
	}
	g.mu.Unlock()
	if err != nil {
		return err
	}
	if changed {
		g.applyManualBlocks()
	}
	g.clientStatsMu.Lock()
	if tracker, ok := g.clientStats[ip]; ok {
		tracker.manualBlocked = false
		tracker.blockReason = ""
		tracker.blockedUntil = time.Time{}
		tracker.blockedAt = time.Time{}
		tracker.consecutiveMisses = 0
	}
	g.clientStatsMu.Unlock()
	return nil
}

func (g *Gateway) getTopClients(limit int) []ClientStats {
	if limit <= 0 {
		return nil
	}
	// Write lock: excludes in-flight counter updates (see trackClientActivity).
	g.clientStatsMu.Lock()
	defer g.clientStatsMu.Unlock()
	if len(g.clientStats) == 0 {
		return nil
	}
	results := make([]ClientStats, 0, len(g.clientStats))
	now := time.Now()
	for _, tracker := range g.clientStats {
		blocked, manual := tracker.snapshotBlocked(now)
		results = append(results, ClientStats{
			IP:                tracker.ip,
			RequestCount:      tracker.requests,
			LastSeen:          tracker.lastSeen,
			LastPath:          tracker.lastPath,
			LastRouteID:       tracker.lastRouteID,
			LastStatus:        tracker.lastStatus,
			ConsecutiveMisses: tracker.consecutiveMisses,
			TotalMisses:       tracker.totalMisses,
			Blocked:           blocked,
			BlockedUntil:      tracker.blockedUntil,
			BlockedReason:     tracker.blockReason,
			ManualBlock:       manual,
		})
	}
	sort.Slice(results, func(i, j int) bool {
		if results[i].RequestCount == results[j].RequestCount {
			return results[i].LastSeen.After(results[j].LastSeen)
		}
		return results[i].RequestCount > results[j].RequestCount
	})
	if len(results) > limit {
		results = results[:limit]
	}
	return results
}

func (g *Gateway) getBlockedClients() []BlockedClient {
	g.clientStatsMu.Lock()
	defer g.clientStatsMu.Unlock()
	blocked := make([]BlockedClient, 0)
	now := time.Now()
	for _, tracker := range g.clientStats {
		isBlocked, manual := tracker.snapshotBlocked(now)
		if !isBlocked {
			continue
		}
		blocked = append(blocked, BlockedClient{
			IP:           tracker.ip,
			Manual:       manual,
			BlockedAt:    tracker.blockedAt,
			BlockedUntil: tracker.blockedUntil,
			Reason:       tracker.blockReason,
		})
	}
	sort.Slice(blocked, func(i, j int) bool {
		return blocked[i].BlockedAt.After(blocked[j].BlockedAt)
	})
	return blocked
}

func (t *clientStatsTracker) snapshotBlocked(now time.Time) (bool, bool) {
	manual := false
	blocked := false
	if t.manualBlocked {
		manual = t.blockedUntil.IsZero() || t.blockedUntil.After(now)
		blocked = manual
	}
	if !blocked && !t.blockedUntil.IsZero() && t.blockedUntil.After(now) {
		blocked = true
	}
	return blocked, manual && blocked
}

// GetStats returns the current gateway statistics
func (g *Gateway) GetStats() GatewayStats {
	uptime := time.Since(g.stats.startTime).Seconds()
	totalRequests := g.stats.totalRequests.Load()

	var avgLatency float64
	if totalRequests > 0 {
		avgLatency = float64(g.stats.totalLatency.Load()) / float64(totalRequests)
	}

	var requestsPerSec float64
	if uptime > 0 {
		requestsPerSec = float64(totalRequests) / uptime
	}

	g.stats.mu.RLock()
	serviceStats := make([]ServiceStats, 0, len(g.stats.serviceStats))
	for serviceID, stats := range g.stats.serviceStats {
		requests := stats.requests.Load()
		var svcAvgLatency float64
		if requests > 0 {
			svcAvgLatency = float64(stats.totalLatency.Load()) / float64(requests)
		}
		serviceStats = append(serviceStats, ServiceStats{
			ServiceID:      serviceID,
			Requests:       requests,
			Errors:         stats.errors.Load(),
			AverageLatency: svcAvgLatency,
		})
	}
	g.stats.mu.RUnlock()

	stats := GatewayStats{
		TotalRequests:  totalRequests,
		TotalErrors:    g.stats.totalErrors.Load(),
		Uptime:         int64(uptime),
		RequestsPerSec: requestsPerSec,
		AverageLatency: avgLatency,
		ServiceStats:   serviceStats,
		RateLimitStats: RateLimitStats{
			TotalLimited: g.stats.rateLimited.Load(),
		},
	}
	if cfg := g.getClientSecurityConfig(); cfg != nil && cfg.TrackingEnabled {
		stats.TopClients = g.getTopClients(cfg.TopClientLimit)
		stats.BlockedClients = g.getBlockedClients()
	}
	return stats
}

// GetServiceHealth returns the health status of all services
func (g *Gateway) GetServiceHealth() []ServiceHealth {
	g.mu.RLock()
	defer g.mu.RUnlock()

	health := make([]ServiceHealth, 0, len(g.serviceHealth))
	for _, h := range g.serviceHealth {
		health = append(health, *h)
	}
	return health
}

// AddService adds a new service to the gateway
func (g *Gateway) AddService(service Service) error {
	g.mu.Lock()
	defer g.mu.Unlock()

	// Check for duplicate ID
	for _, svc := range g.config.Services {
		if svc.ID == service.ID {
			return fmt.Errorf("service with ID %s already exists", service.ID)
		}
	}

	g.config.Services = append(g.config.Services, service)
	g.rebuildServiceIndexLocked()

	return g.saveConfigLocked()
}

// UpdateService updates an existing service
func (g *Gateway) UpdateService(service Service) error {
	g.mu.Lock()
	defer g.mu.Unlock()

	for i, svc := range g.config.Services {
		if svc.ID == service.ID {
			g.config.Services[i] = service
			g.services[service.ID] = &g.config.Services[i]
			return g.saveConfigLocked()
		}
	}

	return fmt.Errorf("service with ID %s not found", service.ID)
}

// DeleteService removes a service from the gateway
func (g *Gateway) DeleteService(serviceID string) error {
	g.mu.Lock()
	defer g.mu.Unlock()

	for i, svc := range g.config.Services {
		if svc.ID == serviceID {
			g.config.Services = append(g.config.Services[:i], g.config.Services[i+1:]...)
			g.rebuildServiceIndexLocked()
			delete(g.serviceHealth, serviceID)
			delete(g.lastHealthCheck, serviceID)
			return g.saveConfigLocked()
		}
	}

	return fmt.Errorf("service with ID %s not found", serviceID)
}

// AddRoute adds a new route to the gateway. The route's UpstreamID must
// reference an existing Upstream.
func (g *Gateway) AddRoute(route Route) error {
	g.mu.Lock()
	defer g.mu.Unlock()

	if route.UpstreamID == "" {
		return fmt.Errorf("route upstream_id is required")
	}
	if _, ok := g.upstreams[route.UpstreamID]; !ok {
		return fmt.Errorf("upstream %s not found", route.UpstreamID)
	}
	for _, r := range g.config.Routes {
		if r.ID == route.ID {
			return fmt.Errorf("route with ID %s already exists", route.ID)
		}
	}
	if err := prepareRouteAuth(&route, nil); err != nil {
		return err
	}

	g.config.Routes = append(g.config.Routes, route)
	g.refreshRoutes()

	return g.saveConfigLocked()
}

// UpdateRoute updates an existing route
func (g *Gateway) UpdateRoute(route Route) error {
	g.mu.Lock()
	defer g.mu.Unlock()

	if route.UpstreamID == "" {
		return fmt.Errorf("route upstream_id is required")
	}
	if _, ok := g.upstreams[route.UpstreamID]; !ok {
		return fmt.Errorf("upstream %s not found", route.UpstreamID)
	}
	for i, r := range g.config.Routes {
		if r.ID == route.ID {
			existing := g.config.Routes[i]
			if err := prepareRouteAuth(&route, &existing); err != nil {
				return err
			}
			g.config.Routes[i] = route
			g.refreshRoutes()
					return g.saveConfigLocked()
		}
	}

	return fmt.Errorf("route with ID %s not found", route.ID)
}

// prepareRouteAuth normalizes and validates auth fields before persistence.
// - basic: hashes any plaintext passwords; preserves an unchanged password by
//   reusing the matching existing user's hash when both Password and PasswordHash
//   are empty on input. Drops users that end up without a hash.
// - jwt: rejects routes with no secret configured.
// - header: rejects routes with no headers configured.
// When prev is nil (new route), unchanged-password preservation is skipped.
func prepareRouteAuth(route *Route, prev *Route) error {
	if !route.AuthRequired {
		// still wipe any incidental plaintext on auth users to be safe
		for i := range route.BasicAuthUsers {
			route.BasicAuthUsers[i].Password = ""
		}
		return nil
	}

	switch route.AuthType {
	case "basic":
		var prevUsers []BasicAuthUser
		if prev != nil {
			prevUsers = prev.BasicAuthUsers
		}
		cleaned := make([]BasicAuthUser, 0, len(route.BasicAuthUsers))
		for _, u := range route.BasicAuthUsers {
			u.Username = strings.TrimSpace(u.Username)
			if u.Username == "" {
				continue
			}
			switch {
			case u.Password != "":
				hash, err := bcrypt.GenerateFromPassword([]byte(u.Password), bcrypt.DefaultCost)
				if err != nil {
					return fmt.Errorf("hash password for %s: %w", u.Username, err)
				}
				u.PasswordHash = string(hash)
			case u.PasswordHash == "":
				// no new password and no incoming hash — try to preserve existing
				for _, pu := range prevUsers {
					if pu.Username == u.Username && pu.PasswordHash != "" {
						u.PasswordHash = pu.PasswordHash
						break
					}
				}
			}
			u.Password = ""
			if u.PasswordHash == "" {
				// no credential at all — skip rather than store a useless entry
				continue
			}
			cleaned = append(cleaned, u)
		}
		if len(cleaned) == 0 {
			return fmt.Errorf("basic auth requires at least one user with a password")
		}
		route.BasicAuthUsers = cleaned
		route.JWT = nil
		route.AuthHeaders = nil

	case "jwt":
		if route.JWT == nil || strings.TrimSpace(route.JWT.Secret) == "" {
			return fmt.Errorf("jwt auth requires a non-empty secret")
		}
		route.BasicAuthUsers = nil
		route.AuthHeaders = nil

	case "header":
		hasOne := false
		for _, h := range route.AuthHeaders {
			if strings.TrimSpace(h.Key) != "" {
				hasOne = true
				break
			}
		}
		if !hasOne {
			return fmt.Errorf("header auth requires at least one header key")
		}
		route.BasicAuthUsers = nil
		route.JWT = nil

	default:
		return fmt.Errorf("unsupported auth_type %q (expected basic, jwt, or header)", route.AuthType)
	}
	return nil
}

// ListUpstreams returns a copy of all upstream pools.
func (g *Gateway) ListUpstreams() []Upstream {
	g.mu.RLock()
	defer g.mu.RUnlock()
	if g.config == nil || len(g.config.Upstreams) == 0 {
		return []Upstream{}
	}
	out := make([]Upstream, len(g.config.Upstreams))
	copy(out, g.config.Upstreams)
	return out
}

// GetUpstream returns a copy of the upstream with the given ID, or nil.
func (g *Gateway) GetUpstream(id string) *Upstream {
	g.mu.RLock()
	defer g.mu.RUnlock()
	for i := range g.config.Upstreams {
		if g.config.Upstreams[i].ID == id {
			c := g.config.Upstreams[i]
			return &c
		}
	}
	return nil
}

// AddUpstream registers a new upstream pool.
func (g *Gateway) AddUpstream(upstream Upstream) error {
	if err := validateUpstream(&upstream); err != nil {
		return err
	}
	g.mu.Lock()
	defer g.mu.Unlock()

	for _, t := range upstream.Targets {
		if _, ok := g.services[t.ServiceID]; !ok {
			return fmt.Errorf("target service %s not found", t.ServiceID)
		}
	}
	for _, up := range g.config.Upstreams {
		if up.ID == upstream.ID {
			return fmt.Errorf("upstream with ID %s already exists", upstream.ID)
		}
	}

	g.config.Upstreams = append(g.config.Upstreams, upstream)
	g.upstreams[upstream.ID] = &g.config.Upstreams[len(g.config.Upstreams)-1]
	return g.saveConfigLocked()
}

// UpdateUpstream replaces an existing upstream pool by ID.
func (g *Gateway) UpdateUpstream(upstream Upstream) error {
	if err := validateUpstream(&upstream); err != nil {
		return err
	}
	g.mu.Lock()
	defer g.mu.Unlock()

	for _, t := range upstream.Targets {
		if _, ok := g.services[t.ServiceID]; !ok {
			return fmt.Errorf("target service %s not found", t.ServiceID)
		}
	}
	for i, up := range g.config.Upstreams {
		if up.ID == upstream.ID {
			g.config.Upstreams[i] = upstream
			g.upstreams[upstream.ID] = &g.config.Upstreams[i]
					return g.saveConfigLocked()
		}
	}
	return fmt.Errorf("upstream with ID %s not found", upstream.ID)
}

// DeleteUpstream removes an upstream pool. Fails if any HTTP route still
// references it (callers must delete dependent routes first).
func (g *Gateway) DeleteUpstream(id string) error {
	g.mu.Lock()
	defer g.mu.Unlock()

	for _, r := range g.config.Routes {
		if r.UpstreamID == id {
			return fmt.Errorf("upstream %s is in use by route %s", id, r.ID)
		}
	}
	for i, up := range g.config.Upstreams {
		if up.ID == id {
			g.config.Upstreams = append(g.config.Upstreams[:i], g.config.Upstreams[i+1:]...)
			delete(g.upstreams, id)
			g.upstreamRuntimeMu.Lock()
			delete(g.upstreamRuntimes, id)
			g.upstreamRuntimeMu.Unlock()
			return g.saveConfigLocked()
		}
	}
	return fmt.Errorf("upstream with ID %s not found", id)
}

func validateUpstream(u *Upstream) error {
	if u.ID == "" {
		return fmt.Errorf("upstream id is required")
	}
	if len(u.Targets) == 0 {
		return fmt.Errorf("upstream must have at least one target")
	}
	switch u.Strategy {
	case "", StrategyRoundRobin, StrategyWeighted, StrategyRandom, StrategyLeastConn:
	default:
		return fmt.Errorf("unknown strategy %q", u.Strategy)
	}
	if u.Sticky != nil {
		switch u.Sticky.Mode {
		case "", StickyIPHash, StickyCookie, StickyHeader:
		default:
			return fmt.Errorf("unknown sticky mode %q", u.Sticky.Mode)
		}
		if u.Sticky.Mode == StickyHeader && u.Sticky.HeaderName == "" {
			return fmt.Errorf("sticky header mode requires header_name")
		}
	}
	return nil
}

// DeleteRoute removes a route from the gateway
func (g *Gateway) DeleteRoute(routeID string) error {
	g.mu.Lock()
	defer g.mu.Unlock()

	for i, r := range g.config.Routes {
		if r.ID == routeID {
			g.config.Routes = append(g.config.Routes[:i], g.config.Routes[i+1:]...)
			g.refreshRoutes()
			return g.saveConfigLocked()
		}
	}

	return fmt.Errorf("route with ID %s not found", routeID)
}

// ListUDPRoutes returns all UDP routes from the current config.
func (g *Gateway) ListUDPRoutes() []UDPRoute {
	g.mu.RLock()
	defer g.mu.RUnlock()
	if g.config == nil || len(g.config.UDPRoutes) == 0 {
		return nil
	}
	out := make([]UDPRoute, len(g.config.UDPRoutes))
	copy(out, g.config.UDPRoutes)
	return out
}

// AddUDPRoute adds a new UDP route and restarts the gateway if running.
func (g *Gateway) AddUDPRoute(route UDPRoute) error {
	g.mu.RLock()
	for _, r := range g.config.UDPRoutes {
		if r.ID == route.ID {
			g.mu.RUnlock()
			return fmt.Errorf("UDP route with ID %s already exists", route.ID)
		}
	}
	if _, ok := g.services[route.ServiceID]; !ok {
		g.mu.RUnlock()
		return fmt.Errorf("service %s not found", route.ServiceID)
	}
	cfgCopy := *g.config
	cfgCopy.UDPRoutes = make([]UDPRoute, len(g.config.UDPRoutes)+1)
	copy(cfgCopy.UDPRoutes, g.config.UDPRoutes)
	cfgCopy.UDPRoutes[len(cfgCopy.UDPRoutes)-1] = route
	g.mu.RUnlock()

	return g.UpdateConfig(&cfgCopy)
}

// RemoveUDPRoute removes a UDP route by ID and restarts the gateway if running.
func (g *Gateway) RemoveUDPRoute(routeID string) error {
	g.mu.RLock()
	for i, r := range g.config.UDPRoutes {
		if r.ID == routeID {
			cfgCopy := *g.config
			cfgCopy.UDPRoutes = append(append([]UDPRoute{}, g.config.UDPRoutes[:i]...), g.config.UDPRoutes[i+1:]...)
			g.mu.RUnlock()
			return g.UpdateConfig(&cfgCopy)
		}
	}
	g.mu.RUnlock()
	return fmt.Errorf("UDP route with ID %s not found", routeID)
}

// ListTCPRoutes returns all TCP routes from the current config.
func (g *Gateway) ListTCPRoutes() []TCPRoute {
	g.mu.RLock()
	defer g.mu.RUnlock()
	if g.config == nil || len(g.config.TCPRoutes) == 0 {
		return nil
	}
	out := make([]TCPRoute, len(g.config.TCPRoutes))
	copy(out, g.config.TCPRoutes)
	return out
}

// AddTCPRoute adds a new TCP route and restarts the gateway if running.
func (g *Gateway) AddTCPRoute(route TCPRoute) error {
	g.mu.RLock()
	for _, r := range g.config.TCPRoutes {
		if r.ID == route.ID {
			g.mu.RUnlock()
			return fmt.Errorf("TCP route with ID %s already exists", route.ID)
		}
	}
	if _, ok := g.services[route.ServiceID]; !ok {
		g.mu.RUnlock()
		return fmt.Errorf("service %s not found", route.ServiceID)
	}
	cfgCopy := *g.config
	cfgCopy.TCPRoutes = make([]TCPRoute, len(g.config.TCPRoutes)+1)
	copy(cfgCopy.TCPRoutes, g.config.TCPRoutes)
	cfgCopy.TCPRoutes[len(cfgCopy.TCPRoutes)-1] = route
	g.mu.RUnlock()

	return g.UpdateConfig(&cfgCopy)
}

// RemoveTCPRoute removes a TCP route by ID and restarts the gateway if running.
func (g *Gateway) RemoveTCPRoute(routeID string) error {
	g.mu.RLock()
	for i, r := range g.config.TCPRoutes {
		if r.ID == routeID {
			cfgCopy := *g.config
			cfgCopy.TCPRoutes = append(append([]TCPRoute{}, g.config.TCPRoutes[:i]...), g.config.TCPRoutes[i+1:]...)
			g.mu.RUnlock()
			return g.UpdateConfig(&cfgCopy)
		}
	}
	g.mu.RUnlock()
	return fmt.Errorf("TCP route with ID %s not found", routeID)
}

// refreshRoutes rebuilds and sorts the routes slice (must be called with lock held)
func (g *Gateway) refreshRoutes() {
	g.routes = make([]*Route, len(g.config.Routes))
	for i := range g.config.Routes {
		g.routes[i] = &g.config.Routes[i]
	}
	sort.Slice(g.routes, func(i, j int) bool {
		return g.routes[i].Priority > g.routes[j].Priority
	})
}

// StartAll starts the gateway if configured to be enabled
func (g *Gateway) StartAll() {
	if !g.running {
		if err := g.Start(); err != nil {
			log.Printf("API Gateway: Failed to auto-start: %v", err)
		}
	}

	// Start certificate renewer if Let's Encrypt is enabled with auto-renew
	if g.config.LetsEncrypt != nil && g.config.LetsEncrypt.Enabled && g.config.LetsEncrypt.AutoRenew {
		GetCertificateRenewer(g).Start()
	}

	// Start telemetry exporter if observability is enabled
	if g.config.Observability != nil && g.config.Observability.Enabled {
		exporter := GetTelemetryExporter()
		exporter.Configure(g.config.Observability)
		exporter.Start()
	}
}

// Validate validates a request manually for testing
func (g *Gateway) Validate(method, path, host string, headers map[string]string) (*Route, *Service, error) {
	// Create a mock request
	req, err := http.NewRequest(method, "http://"+host+path, nil)
	if err != nil {
		return nil, nil, err
	}
	req.Host = host
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	route := g.matchRoute(req)
	if route == nil {
		return nil, nil, fmt.Errorf("no matching route")
	}

	service, _, release, err := g.pickBackend(route, req, getClientIP(req))
	if err != nil {
		return route, nil, err
	}
	release()
	return route, service, nil
}

// HealthCheckNow triggers an immediate health check for a service
func (g *Gateway) HealthCheckNow(serviceID string) (*ServiceHealth, error) {
	g.mu.RLock()
	service := g.services[serviceID]
	g.mu.RUnlock()

	if service == nil {
		return nil, fmt.Errorf("service not found")
	}

	if service.HealthCheck == nil {
		return nil, fmt.Errorf("service has no health check configured")
	}

	g.checkServiceHealth(service)

	g.mu.RLock()
	health := g.serviceHealth[serviceID]
	g.mu.RUnlock()

	if health == nil {
		return nil, fmt.Errorf("health check not completed")
	}

	return health, nil
}

// TestUpstream tests connectivity to an upstream service
func (g *Gateway) TestUpstream(host string, port int, path string) (int, int64, error) {
	targetURL := fmt.Sprintf("http://%s:%d%s", host, port, path)

	startTime := time.Now()
	resp, err := g.httpClient.Get(targetURL)
	latency := time.Since(startTime).Milliseconds()

	if err != nil {
		return 0, latency, err
	}
	defer resp.Body.Close()

	// Read and discard body
	io.Copy(io.Discard, resp.Body)

	return resp.StatusCode, latency, nil
}

// GetAccessLogs returns recent access logs (placeholder for future implementation)
func (g *Gateway) GetAccessLogs(limit int) []RequestLog {
	// In a real implementation, this would read from a log file or database
	return []RequestLog{}
}

type bodyLogInfo struct {
	body      string
	truncated bool
	size      int64
}

type loggingResponseWriter struct {
	http.ResponseWriter
	body         bytes.Buffer
	limit        int
	statusCode   int
	bytesWritten int64
	idle         *idleDeadline // nil for gRPC and SSE, whose deadlines are cleared
}

func newLoggingResponseWriter(w http.ResponseWriter, limit int) *loggingResponseWriter {
	return &loggingResponseWriter{ResponseWriter: w, limit: limit}
}

func (lrw *loggingResponseWriter) WriteHeader(code int) {
	lrw.statusCode = code
	lrw.ResponseWriter.WriteHeader(code)
}

func (lrw *loggingResponseWriter) Write(b []byte) (int, error) {
	if lrw.statusCode == 0 {
		lrw.statusCode = http.StatusOK
	}
	if lrw.limit == 0 {
		// Body capture disabled (memory pressure): count the bytes, buffer none.
	} else if lrw.limit < 0 {
		lrw.body.Write(b)
	} else {
		remaining := lrw.limit - lrw.body.Len()
		if remaining > 0 {
			copyLen := remaining
			if copyLen > len(b) {
				copyLen = len(b)
			}
			if copyLen > 0 {
				lrw.body.Write(b[:copyLen])
			}
		}
	}
	lrw.bytesWritten += int64(len(b))
	n, err := lrw.ResponseWriter.Write(b)
	if n > 0 {
		// After the write, not before: an upstream that goes silent mid
		// response must find the deadline expired when it resumes.
		lrw.idle.writeProgress()
	}
	return n, err
}

func (lrw *loggingResponseWriter) StatusCode() int {
	if lrw.statusCode == 0 {
		return http.StatusOK
	}
	return lrw.statusCode
}

func (lrw *loggingResponseWriter) LogInfo() bodyLogInfo {
	truncated := lrw.limit == 0 && lrw.bytesWritten > 0
	if lrw.limit > 0 {
		truncated = lrw.body.Len() >= lrw.limit && lrw.bytesWritten > int64(lrw.limit)
	}
	return bodyLogInfo{
		body:      lrw.body.String(),
		truncated: truncated,
		size:      lrw.bytesWritten,
	}
}

// Unwrap lets http.ResponseController reach the underlying writer (deadlines,
// full duplex) through the logging wrapper.
func (lrw *loggingResponseWriter) Unwrap() http.ResponseWriter {
	return lrw.ResponseWriter
}

func (lrw *loggingResponseWriter) Flush() {
	if flusher, ok := lrw.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
	lrw.idle.writeProgress()
}

func (lrw *loggingResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if hijacker, ok := lrw.ResponseWriter.(http.Hijacker); ok {
		return hijacker.Hijack()
	}
	return nil, nil, fmt.Errorf("http.Hijacker not supported")
}

func (lrw *loggingResponseWriter) Push(target string, opts *http.PushOptions) error {
	if pusher, ok := lrw.ResponseWriter.(http.Pusher); ok {
		return pusher.Push(target, opts)
	}
	return http.ErrNotSupported
}
