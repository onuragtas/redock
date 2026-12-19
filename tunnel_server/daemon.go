package tunnel_server

import (
	"bufio"
	"crypto/tls"
	"encoding/binary"
	"fmt"
	"io"
	"log"
	"net"
	"redock/api_gateway"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	maxAuthLineLen        = 4096
	authOKReply           = "AUTH_OK\n"
	authFailReply         = "AUTH_FAILED\n"
	maxFramePayload       = 2 * 1024 * 1024 // 2MB
	frameTypeControl      = 0
	frameTypeData         = 1
	protocolTCP           = 0
	protocolUDP           = 1
	backendBufSize        = 32 * 1024
	udpBackendPortOffset  = 10000 // Gateway 0.0.0.0:Port UDP -> daemon 127.0.0.1:(Port+10000)
	tcpBackendPortOffset  = 20000 // Gateway 0.0.0.0:Port TCP -> daemon 127.0.0.1:(Port+20000)
	httpBackendPortOffset = 30000 // HTTP backend daemon 127.0.0.1:(Port+30000); böylece 0.0.0.0:Port gateway'e kalır (PORTS.md)
	// clientReadTimeout reaps a dead/half-open client connection: clients PING every
	// few seconds, so if no frame arrives within this window the return path is gone
	// and we close + unbind so the domain doesn't stay zombie-bound.
	clientReadTimeout = 60 * time.Second
	// bindFlapGuard: if a domain was (re)bound within this window, a competing BIND
	// from a different connection is rejected instead of kicking the incumbent. This
	// breaks the per-second bind ping-pong when two clients fight over one domain.
	bindFlapGuard = 5 * time.Second

	// Limits that keep one party from exhausting the daemon.
	daemonHandshakeTimeout = 10 * time.Second // TLS handshake + auth line
	maxDaemonConns         = 2000             // all connections at once
	maxDaemonConnsPerIP    = 20               // connections from one address at once
	maxConnsPerPrincipal   = 10               // authenticated connections of one user/agent
	maxTCPStreamsPerClient = 512              // concurrent TCP/HTTP streams through one client
	maxUDPStreamsPerClient = 1024             // distinct UDP peers tracked for one client
	maxHostRewriteLen      = 253
)

// Kontrol komutları (client -> server): "BIND <subdomain|full_domain>\n", "PING\n", "CLOSE_STREAM <id>\n"
// Server yanıtları: "BIND_OK\n", "BIND_FAILED <reason>\n", "PONG\n", "NEW_STREAM <id> tcp|http\n", "CLOSE_STREAM <id>\n"

// Client represents a tunnel client connected to the daemon (one TCP connection, validated by OAuth2 token).
type Client struct {
	Principal   Principal
	UserID      uint // Principal.UserID (0 for agents); kept for logs and lookups
	RemoteIP    string
	Conn        net.Conn
	ConnectedAt time.Time
	WriteMu     sync.Mutex // serialise all writes to Conn so control and data frames do not interleave
	tcpStreams  atomic.Int32
	udpStreams  int // guarded by udpStreamsMu
}

// streamKey identifies a single TCP stream (client + stream_id).
type streamKey struct {
	client   *Client
	streamID uint32
}

// stream holds the backend connection for a tunneled TCP stream.
type stream struct {
	backend net.Conn
}

// udpStream holds the remote addr for a tunneled UDP stream (gateway tarafı; cevap bu adrese yazılır).
type udpStream struct {
	clientAddr *net.UDPAddr
	port       int
}

var (
	daemonMu              sync.Mutex
	daemonListener        net.Listener
	clientsMu             sync.RWMutex
	clients               map[net.Conn]*Client
	boundDomainsMu        sync.RWMutex
	boundDomains          map[string]*Client   // fullDomain -> client that receives traffic for this domain
	lastBoundAt           map[string]time.Time // fullDomain -> last (re)bind time, for flap guard
	daemonRunning         bool
	backendListenersMu    sync.Mutex
	backendListeners      map[int]net.Listener // port -> TCP listener (HTTP backend)
	backendTCPListenersMu sync.Mutex
	backendTCPListeners   map[int]net.Listener // internalTcpPort -> raw TCP listener
	backendUDPConnsMu     sync.Mutex
	backendUDPConns       map[int]*net.UDPConn // port -> UDP conn
	streamsMu             sync.RWMutex
	streams               map[streamKey]*stream
	udpStreamsMu          sync.RWMutex
	udpStreams            map[streamKey]*udpStream
	udpStreamByAddr       map[string]streamKey // "port:addr" -> streamKey (aynı clientAddr için stream_id tekrar kullanılır)
	clientNextStreamIDMu  sync.Mutex
	clientNextStreamID    map[*Client]uint32
	connCountMu           sync.Mutex
	connTotal             int
	connPerIP             = map[string]int{}
)

// acquireConnSlot counts a new connection from ip, refusing it over the limits.
func acquireConnSlot(ip string) bool {
	connCountMu.Lock()
	defer connCountMu.Unlock()
	if connTotal >= maxDaemonConns || connPerIP[ip] >= maxDaemonConnsPerIP {
		return false
	}
	connTotal++
	connPerIP[ip]++
	return true
}

func releaseConnSlot(ip string) {
	connCountMu.Lock()
	defer connCountMu.Unlock()
	connTotal--
	if connPerIP[ip] <= 1 {
		delete(connPerIP, ip)
	} else {
		connPerIP[ip]--
	}
}

func connRemoteIP(c net.Conn) string {
	host, _, err := net.SplitHostPort(c.RemoteAddr().String())
	if err != nil {
		return c.RemoteAddr().String()
	}
	return host
}

// principalConnCount returns how many live connections p has.
func principalConnCount(p Principal) int {
	clientsMu.RLock()
	defer clientsMu.RUnlock()
	n := 0
	for _, c := range clients {
		if c.Principal == p {
			n++
		}
	}
	return n
}

// DisconnectPrincipal closes every live connection of p (a disabled user, a
// revoked agent); their domains unbind as the connections end.
func DisconnectPrincipal(p Principal) {
	clientsMu.RLock()
	var conns []net.Conn
	for conn, c := range clients {
		if c.Principal == p {
			conns = append(conns, conn)
		}
	}
	clientsMu.RUnlock()
	for _, conn := range conns {
		_ = conn.Close()
	}
	if len(conns) > 0 {
		log.Printf("tunnel_server: disconnected %d connection(s) of %s", len(conns), p)
	}
}

func init() {
	clients = make(map[net.Conn]*Client)
	boundDomains = make(map[string]*Client)
	lastBoundAt = make(map[string]time.Time)
	backendListeners = make(map[int]net.Listener)
	backendTCPListeners = make(map[int]net.Listener)
	backendUDPConns = make(map[int]*net.UDPConn)
	streams = make(map[streamKey]*stream)
	udpStreams = make(map[streamKey]*udpStream)
	udpStreamByAddr = make(map[string]streamKey)
	clientNextStreamID = make(map[*Client]uint32)
}

// StartDaemon starts the tunnel daemon listener on TunnelListenAddr if enabled.
// Plain TCP for now; TLS can be added later.
func StartDaemon() {
	daemonMu.Lock()
	defer daemonMu.Unlock()
	if daemonRunning || !FeatureEnabled {
		return
	}
	cfg := GetConfig()
	if !cfg.Enabled {
		return
	}
	addr := cfg.TunnelListenAddr
	if addr == "" {
		addr = ":8443"
	}
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		log.Printf("tunnel_server: daemon listen %s: %v", addr, err)
		return
	}
	daemonListener = listener
	daemonRunning = true
	log.Printf("tunnel_server: daemon listening on %s", addr)
	go acceptLoop()
	startAllBackendListeners()
}

// StopDaemon stops the tunnel daemon and closes all client connections.
func StopDaemon() {
	daemonMu.Lock()
	if !daemonRunning {
		daemonMu.Unlock()
		return
	}
	daemonRunning = false
	if daemonListener != nil {
		_ = daemonListener.Close()
		daemonListener = nil
	}
	daemonMu.Unlock()

	stopAllBackendListeners()
	stopAllBackendTCPListeners()
	stopAllBackendUDPListeners()
	closeAllStreams()
	closeAllUDPStreams()

	clientsMu.Lock()
	for _, c := range clients {
		_ = c.Conn.Close()
	}
	clients = make(map[net.Conn]*Client)
	clientsMu.Unlock()
	log.Printf("tunnel_server: daemon stopped")
}

// IsDaemonRunning returns whether the daemon listener is running.
func IsDaemonRunning() bool {
	daemonMu.Lock()
	defer daemonMu.Unlock()
	return daemonRunning
}

func acceptLoop() {
	for {
		conn, err := daemonListener.Accept()
		if err != nil {
			if !daemonRunning {
				return
			}
			log.Printf("tunnel_server: daemon accept: %v", err)
			continue
		}
		go handleConnection(conn)
	}
}

// daemonTLSConfig serves the gateway's certificate to TLS clients. Built lazily
// so it picks up Let's Encrypt renewals (LoadX509KeyPair per handshake).
var daemonTLSConfig = &tls.Config{
	GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
		gw := api_gateway.GetGateway()
		if gw == nil {
			return nil, fmt.Errorf("gateway not initialized")
		}
		cfg := gw.GetConfig()
		if cfg == nil || cfg.TLSCertFile == "" || cfg.TLSKeyFile == "" {
			return nil, fmt.Errorf("no certificate configured")
		}
		cert, err := tls.LoadX509KeyPair(cfg.TLSCertFile, cfg.TLSKeyFile)
		if err != nil {
			return nil, err
		}
		return &cert, nil
	},
}

// prefixConn lets us peek the first byte of a connection (for TLS detection)
// without consuming it, by buffering all reads through a bufio.Reader.
type prefixConn struct {
	net.Conn
	r *bufio.Reader
}

func (p *prefixConn) Read(b []byte) (int, error) { return p.r.Read(b) }

func handleConnection(raw net.Conn) {
	defer raw.Close()

	ip := connRemoteIP(raw)
	if daemonAuthBlocked(ip) {
		return
	}
	if !acquireConnSlot(ip) {
		return
	}
	defer releaseConnSlot(ip)

	// TLS only: the first line carries the token, which must never cross the
	// network in clear text. A TLS handshake record starts with 0x16.
	_ = raw.SetDeadline(time.Now().Add(daemonHandshakeTimeout))
	pc := &prefixConn{Conn: raw, r: bufio.NewReader(raw)}
	first, err := pc.r.Peek(1)
	if err != nil {
		return
	}
	if first[0] != 0x16 {
		log.Printf("tunnel_server: plaintext connection from %s refused (TLS required)", ip)
		return
	}
	conn := tls.Server(pc, daemonTLSConfig)

	// Auth: first line = tunnel token. The handshake and this line must both
	// arrive within daemonHandshakeTimeout.
	// ReadSlice, not ReadString: ReadString keeps growing past the buffer
	// size, so a client could stream bytes without a newline and make the
	// server hold all of them until the handshake deadline. ReadSlice stops
	// at maxAuthLineLen with bufio.ErrBufferFull.
	br := bufio.NewReaderSize(conn, maxAuthLineLen)
	lineBytes, err := br.ReadSlice('\n')
	if err != nil {
		if err == bufio.ErrBufferFull {
			recordDaemonAuthFailure(ip)
		}
		return
	}
	token := strings.TrimSpace(string(lineBytes))
	principal, err := ValidateTunnelToken(token)
	if token == "" || err != nil {
		recordDaemonAuthFailure(ip)
		log.Printf("tunnel_server: daemon auth from %s refused: %v", ip, err)
		_, _ = conn.Write([]byte(authFailReply))
		return
	}
	if principalConnCount(principal) >= maxConnsPerPrincipal {
		log.Printf("tunnel_server: %s has too many connections, refusing %s", principal, ip)
		_, _ = conn.Write([]byte(authFailReply))
		return
	}
	if _, err := conn.Write([]byte(authOKReply)); err != nil {
		return
	}
	_ = raw.SetDeadline(time.Time{})

	client := &Client{
		Principal:   principal,
		UserID:      principal.UserID,
		RemoteIP:    ip,
		Conn:        conn,
		ConnectedAt: time.Now(),
	}
	registerClient(conn, client)
	defer unregisterClient(conn)
	log.Printf("tunnel_server: client connected %s from %s", principal, ip)

	serveClient(client, br)
}

func registerClient(conn net.Conn, c *Client) {
	clientsMu.Lock()
	defer clientsMu.Unlock()
	clients[conn] = c
}

func unregisterClient(conn net.Conn) {
	clientsMu.Lock()
	c, ok := clients[conn]
	if ok {
		delete(clients, conn)
		log.Printf("tunnel_server: client disconnected userID=%d", c.UserID)
	}
	clientsMu.Unlock()
	if ok {
		closeStreamsForClient(c)
		unbindAllDomainsForClient(c)
	}
}

func unbindAllDomainsForClient(c *Client) {
	boundDomainsMu.Lock()
	defer boundDomainsMu.Unlock()
	for fullDomain, bound := range boundDomains {
		if bound == c {
			delete(boundDomains, fullDomain)
			delete(lastBoundAt, fullDomain)
			log.Printf("tunnel_server: unbound domain %s (client disconnected)", fullDomain)
		}
	}
}

// serveClient runs the read loop: length-prefixed frames, control (BIND/PING) and data (3.3).
func serveClient(c *Client, br *bufio.Reader) {
	for {
		// Reap dead/half-open connections: reset the deadline on every frame (incl.
		// PINGs). If the client stops sending, the read times out and we unbind the
		// domain instead of holding it zombie-bound forever.
		_ = c.Conn.SetReadDeadline(time.Now().Add(clientReadTimeout))
		payload, err := readFrame(br)
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				log.Printf("tunnel_server: client userID=%d idle %v, closing (dead connection)", c.UserID, clientReadTimeout)
			} else if err != io.EOF {
				log.Printf("tunnel_server: client read frame userID=%d: %v", c.UserID, err)
			}
			return
		}
		if len(payload) < 1 {
			continue
		}
		typ := payload[0]
		body := payload[1:]
		switch typ {
		// No per-frame logging: a client controls how many frames it sends,
		// and logging each one would let it fill the server's disk.
		case frameTypeControl:
			handleControlMessage(c, body)
		case frameTypeData:
			// stream_id (4) + protocol (1) + data; forwarded to the backend
			handleDataFrame(c, body)
		default:
			return // unknown frame type: protocol violation, drop the client
		}
	}
}

// readFrame reads one frame: 4 byte big-endian length + payload. Returns payload only.
func readFrame(br *bufio.Reader) ([]byte, error) {
	var lenBuf [4]byte
	if _, err := io.ReadFull(br, lenBuf[:]); err != nil {
		return nil, err
	}
	length := binary.BigEndian.Uint32(lenBuf[:])
	if length > maxFramePayload {
		return nil, io.ErrShortBuffer
	}
	if length == 0 {
		return nil, nil
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(br, payload); err != nil {
		return nil, err
	}
	return payload, nil
}

// writeFrameLocked writes a single frame to the client's connection with the client's write mutex held (so control and data frames do not interleave).
func writeFrameLocked(c *Client, payload []byte) error {
	c.WriteMu.Lock()
	defer c.WriteMu.Unlock()
	return writeFrame(c.Conn, payload)
}

func writeFrame(conn net.Conn, payload []byte) error {
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(payload)))
	if _, err := conn.Write(lenBuf[:]); err != nil {
		return err
	}
	_, err := conn.Write(payload)
	return err
}

// writeControlFrameToClient sends a control message to the client (holds WriteMu so frames do not interleave).
func writeControlFrameToClient(c *Client, msg string) error {
	payload := make([]byte, 1+len(msg))
	payload[0] = frameTypeControl
	copy(payload[1:], msg)
	return writeFrameLocked(c, payload)
}

// writeDataFrameToClient sends a data frame to the client (holds WriteMu so frames do not interleave).
func writeDataFrameToClient(c *Client, streamID uint32, protocol byte, data []byte) error {
	payload := make([]byte, 1+4+1+len(data))
	payload[0] = frameTypeData
	binary.BigEndian.PutUint32(payload[1:5], streamID)
	payload[5] = protocol
	copy(payload[6:], data)
	return writeFrameLocked(c, payload)
}

func handleControlMessage(c *Client, body []byte) {
	text := string(body)
	parts := strings.SplitN(text, " ", 2)
	cmd := strings.ToUpper(strings.TrimSpace(parts[0]))
	arg := ""
	if len(parts) > 1 {
		arg = parts[1]
		// BIND arg is "domain\thost_rewrite"; TrimSpace would remove the tab so we'd lose "empty host_rewrite" case.
		if cmd != "BIND" {
			arg = strings.TrimSpace(arg)
		} else {
			arg = strings.TrimSuffix(arg, "\n")
			arg = strings.TrimSuffix(arg, "\r")
		}
	}
	switch cmd {
	case "BIND":
		handleBind(c, arg)
	case "PING":
		_ = writeControlFrameToClient(c, "PONG\n")
	case "CLOSE_STREAM":
		handleCloseStream(c, arg)
	default:
		// unknown command: ignored (not logged; the client controls its length)
	}
}

func handleBind(c *Client, domainArg string) {
	if domainArg == "" {
		_ = writeControlFrameToClient(c, "BIND_FAILED domain required\n")
		return
	}
	// Optional host_rewrite: "domain\thost_rewrite" (tab-separated). If no tab, only domain.
	domainPart := domainArg
	var hostRewrite string
	if idx := strings.Index(domainArg, "\t"); idx >= 0 {
		domainPart = strings.TrimSpace(domainArg[:idx])
		if idx+1 < len(domainArg) {
			hostRewrite = strings.TrimSpace(domainArg[idx+1:])
		}
	}
	if domainPart == "" {
		_ = writeControlFrameToClient(c, "BIND_FAILED domain required\n")
		return
	}
	var d *TunnelDomain
	if strings.Contains(domainPart, ".") {
		d = FindDomainByFullDomain(domainPart)
	} else {
		d = FindDomainBySubdomain(domainPart)
	}
	if d == nil {
		_ = writeControlFrameToClient(c, "BIND_FAILED domain not found\n")
		return
	}
	if !CanBind(c.Principal, d) {
		_ = writeControlFrameToClient(c, "BIND_FAILED forbidden\n")
		return
	}
	// Reject binds for agent domains whose assignment is disabled / auto-connect off,
	// so a disabled tunnel can't (re)bind regardless of the client's poll loop.
	if !AgentDomainActive(d.FullDomain) {
		_ = writeControlFrameToClient(c, "BIND_FAILED assignment disabled\n")
		return
	}
	boundDomainsMu.Lock()
	prev := boundDomains[d.FullDomain]
	// Flap guard: if the domain was (re)bound very recently by a different live
	// connection, this is two clients fighting over one domain. Reject the newcomer
	// (it backs off) and keep the incumbent, instead of kicking it and triggering an
	// endless per-second bind ping-pong. A stable incumbent (last bind older than the
	// guard window) or a freed domain still allows a normal takeover/reconnect.
	if prev != nil && prev != c && time.Since(lastBoundAt[d.FullDomain]) < bindFlapGuard {
		boundDomainsMu.Unlock()
		log.Printf("tunnel_server: domain %s bind rejected (flap guard; held by userID=%d)", d.FullDomain, prev.UserID)
		_ = writeControlFrameToClient(c, "BIND_FAILED domain busy, retry later\n")
		return
	}
	boundDomains[d.FullDomain] = c
	lastBoundAt[d.FullDomain] = time.Now()
	boundDomainsMu.Unlock()
	if prev != nil && prev != c {
		log.Printf("tunnel_server: domain %s rebound, closing previous client userID=%d", d.FullDomain, prev.UserID)
		_ = prev.Conn.Close()
	}
	log.Printf("tunnel_server: domain %s bound to client userID=%d", d.FullDomain, c.UserID)
	now := time.Now()
	d.LastUsedAt = &now
	_ = UpdateDomain(d)
	// Update route HostRewrite when client sent it (tab present): empty = clear, non-empty = override
	if idx := strings.Index(domainArg, "\t"); idx >= 0 && validHostRewrite(hostRewrite) {
		if err := SetTunnelRouteHostRewrite(d, hostRewrite); err != nil {
			log.Printf("tunnel_server: SetTunnelRouteHostRewrite %s: %v", d.FullDomain, err)
		}
	}
	_ = writeControlFrameToClient(c, "BIND_OK\n")
}

// handleDataFrame processes a data frame from client (3.3 TCP, 3.4 UDP). Forward to backend.
func handleDataFrame(c *Client, body []byte) {
	if len(body) < 5 {
		return
	}
	streamID := binary.BigEndian.Uint32(body[0:4])
	protocol := body[4]
	data := body[5:]
	key := streamKey{client: c, streamID: streamID}
	switch protocol {
	case protocolTCP:
		streamsMu.RLock()
		st, ok := streams[key]
		streamsMu.RUnlock()
		if !ok || st == nil {
			return
		}
		if _, err := st.backend.Write(data); err != nil {
			closeStream(key)
			_ = writeControlFrameToClient(c, fmt.Sprintf("CLOSE_STREAM %d\n", streamID))
		}
	case protocolUDP:
		udpStreamsMu.RLock()
		us, ok := udpStreams[key]
		udpStreamsMu.RUnlock()
		if !ok || us == nil {
			return
		}
		backendUDPConnsMu.Lock()
		conn := backendUDPConns[us.port]
		backendUDPConnsMu.Unlock()
		if conn != nil {
			_, _ = conn.WriteToUDP(data, us.clientAddr)
		}
	default:
		return
	}
}

func handleCloseStream(c *Client, arg string) {
	idStr := strings.TrimSpace(arg)
	if idStr == "" {
		return
	}
	id, err := strconv.ParseUint(idStr, 10, 32)
	if err != nil {
		return
	}
	key := streamKey{client: c, streamID: uint32(id)}
	closeStream(key)
}

// GetClientByUserID returns the first connected client for the given tunnel user ID.
// Used later to bind a domain to a client (3.2).
func GetClientByUserID(userID uint) *Client {
	clientsMu.RLock()
	defer clientsMu.RUnlock()
	for _, c := range clients {
		if c.UserID == userID {
			return c
		}
	}
	return nil
}

// ListClients returns a snapshot of connected clients (for debugging/admin).
func ListClients() []*Client {
	clientsMu.RLock()
	defer clientsMu.RUnlock()
	out := make([]*Client, 0, len(clients))
	for _, c := range clients {
		out = append(out, c)
	}
	return out
}

// GetClientByDomain returns the client bound to the given full domain, or nil.
// Used by backend listener (3.3) to forward incoming traffic to the right client.
func GetClientByDomain(fullDomain string) *Client {
	boundDomainsMu.RLock()
	defer boundDomainsMu.RUnlock()
	return boundDomains[fullDomain]
}

// IsDomainBound returns true if a tunnel client is currently bound to the domain (aktif).
func IsDomainBound(fullDomain string) bool {
	return GetClientByDomain(fullDomain) != nil
}

// DisconnectDomain immediately closes the client connection bound to the domain
// (used when an assignment is disabled/removed so the tunnel drops at once
// instead of waiting for the client's poll loop). No-op if nothing is bound.
func DisconnectDomain(fullDomain string) {
	boundDomainsMu.Lock()
	c := boundDomains[fullDomain]
	if c != nil {
		delete(boundDomains, fullDomain)
		delete(lastBoundAt, fullDomain)
	}
	boundDomainsMu.Unlock()
	if c != nil {
		_ = c.Conn.Close()
		log.Printf("tunnel_server: disconnected domain %s (assignment disabled/removed)", fullDomain)
	}
}

// CanBind reports whether p may bind d: a user binds only domains it owns, an
// agent only the domains assigned to it. Domains with neither owner (made by
// the admin outside the agent flow) cannot be bound by anyone.
func CanBind(p Principal, d *TunnelDomain) bool {
	if d == nil {
		return false
	}
	switch {
	case p.IsUser():
		return d.AgentID == 0 && d.UserID != 0 && d.UserID == p.UserID
	case p.IsAgent():
		if d.AgentID == 0 || d.AgentID != p.AgentID {
			return false
		}
		as := AgentAssignmentForDomain(d.FullDomain)
		return as != nil && as.AgentID == p.AgentID
	}
	return false
}

// validHostRewrite accepts an empty value (clear) or a host[:port] made of
// hostname characters, so a client cannot write arbitrary text into the
// gateway's route configuration.
func validHostRewrite(h string) bool {
	if h == "" {
		return true
	}
	if len(h) > maxHostRewriteLen {
		return false
	}
	for _, r := range h {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '-', r == ':', r == '_':
		default:
			return false
		}
	}
	return true
}

// BoundClientUserID returns the tunnel user ID of the client bound to the domain, or 0 if none.
func BoundClientUserID(fullDomain string) uint {
	c := GetClientByDomain(fullDomain)
	if c == nil {
		return 0
	}
	return c.UserID
}

// GetDomainByPort returns the tunnel domain for the given public port.
func GetDomainByPort(port int) *TunnelDomain {
	all := AllDomains()
	for _, d := range all {
		if d.Port == port {
			return d
		}
	}
	return nil
}

// internalHttpPort returns the port the daemon listens on for HTTP backend (gateway 80/443 -> 127.0.0.1:this).
func internalHttpPort(domainPort int) int {
	return domainPort + httpBackendPortOffset
}

// GetDomainByInternalHttpPort returns the domain for the given daemon HTTP backend port.
func GetDomainByInternalHttpPort(internalPort int) *TunnelDomain {
	all := AllDomains()
	for _, d := range all {
		if needHTTPForDomain(d) && internalHttpPort(d.Port) == internalPort {
			return d
		}
	}
	return nil
}

// needHTTPForDomain returns true if domain uses HTTP/HTTPS backend.
func needHTTPForDomain(d *TunnelDomain) bool {
	h, _, _ := protoNeeds(d.Protocol)
	return h
}

// internalUDPPort returns the port the daemon listens on for UDP backend (gateway forwards to this).
func internalUDPPort(domainPort int) int {
	return domainPort + udpBackendPortOffset
}

// GetDomainByInternalUDPPort returns the domain for the given daemon UDP backend port (Port+offset).
func GetDomainByInternalUDPPort(internalPort int) *TunnelDomain {
	all := AllDomains()
	for _, d := range all {
		if needUDPForDomain(d) && internalUDPPort(d.Port) == internalPort {
			return d
		}
	}
	return nil
}

// internalTcpPort returns the port the daemon listens on for raw TCP backend (gateway forwards to this).
func internalTcpPort(domainPort int) int {
	return domainPort + tcpBackendPortOffset
}

// GetDomainByInternalTCPPort returns the domain for the given daemon raw TCP backend port (Port+offset).
func GetDomainByInternalTCPPort(internalPort int) *TunnelDomain {
	all := AllDomains()
	for _, d := range all {
		if needTCPForDomain(d) && internalTcpPort(d.Port) == internalPort {
			return d
		}
	}
	return nil
}

func needTCPForDomain(d *TunnelDomain) bool {
	_, t, _ := protoNeeds(d.Protocol)
	return t
}

// --- Backend TCP listeners (3.3: gateway proxies to 127.0.0.1:port, we accept and forward to client) ---

func startAllBackendListeners() {
	for _, d := range AllDomains() {
		if needHTTPForDomain(d) {
			StartBackendListener(d.Port)
		}
		if needTCPForDomain(d) {
			StartBackendTCPListener(internalTcpPort(d.Port))
		}
		if needUDPForDomain(d) {
			StartBackendUDPListener(internalUDPPort(d.Port))
		}
	}
}

func needUDPForDomain(d *TunnelDomain) bool {
	_, _, u := protoNeeds(d.Protocol)
	return u
}

// StartBackendListener starts listening on 127.0.0.1:(port+30000) for HTTP backend so 0.0.0.0:port stays free for gateway TCP/UDP.
func StartBackendListener(port int) {
	backendListenersMu.Lock()
	defer backendListenersMu.Unlock()
	if _, ok := backendListeners[port]; ok {
		return
	}
	internalPort := internalHttpPort(port)
	addr := fmt.Sprintf("127.0.0.1:%d", internalPort)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		log.Printf("tunnel_server: backend listen %s: %v", addr, err)
		return
	}
	backendListeners[port] = ln
	log.Printf("tunnel_server: backend listening on %s (domain port %d)", addr, port)
	go backendAcceptLoop(internalPort, ln)
}

// StopBackendListener stops the backend listener for the given port. Call when domain is deleted.
func StopBackendListener(port int) {
	backendListenersMu.Lock()
	ln, ok := backendListeners[port]
	if ok {
		delete(backendListeners, port)
	}
	backendListenersMu.Unlock()
	if ok && ln != nil {
		_ = ln.Close()
		log.Printf("tunnel_server: backend stopped port %d", port)
	}
}

func stopAllBackendListeners() {
	backendListenersMu.Lock()
	list := make(map[int]net.Listener)
	for p, ln := range backendListeners {
		list[p] = ln
	}
	backendListeners = make(map[int]net.Listener)
	backendListenersMu.Unlock()
	for _, ln := range list {
		if ln != nil {
			_ = ln.Close()
		}
	}
}

func backendAcceptLoop(port int, ln net.Listener) {
	for {
		backendConn, err := ln.Accept()
		if err != nil {
			return
		}
		go handleBackendConnection(port, backendConn)
	}
}

func handleBackendConnection(internalPort int, backendConn net.Conn) {
	defer backendConn.Close()
	d := GetDomainByInternalHttpPort(internalPort)
	if d == nil {
		return
	}
	handleBackendTCPStream(d, backendConn, "http")
}

// handleBackendTCPStream finds client by domain and forwards backendConn bidirectionally to the tunnel client.
// streamType is "http" (from HTTP/HTTPS gateway) or "tcp" (from raw TCP gateway).
func handleBackendTCPStream(d *TunnelDomain, backendConn net.Conn, streamType string) {
	if streamType != "http" && streamType != "tcp" {
		streamType = "tcp"
	}
	client := GetClientByDomain(d.FullDomain)
	if client == nil {
		return
	}
	if client.tcpStreams.Add(1) > maxTCPStreamsPerClient {
		client.tcpStreams.Add(-1)
		log.Printf("tunnel_server: %s at stream limit, dropping connection for %s", client.Principal, d.FullDomain)
		return
	}
	defer client.tcpStreams.Add(-1)
	streamID := allocateStreamID(client)
	key := streamKey{client: client, streamID: streamID}
	streamsMu.Lock()
	streams[key] = &stream{backend: backendConn}
	streamsMu.Unlock()
	defer func() {
		closeStream(key)
		_ = writeControlFrameToClient(client, fmt.Sprintf("CLOSE_STREAM %d\n", streamID))
	}()

	msg := fmt.Sprintf("NEW_STREAM %d %s\n", streamID, streamType)
	_ = writeControlFrameToClient(client, msg)

	buf := make([]byte, backendBufSize)
	for {
		n, err := backendConn.Read(buf)
		if err != nil {
			return
		}
		if n == 0 {
			continue
		}
		if err := writeDataFrameToClient(client, streamID, protocolTCP, buf[:n]); err != nil {
			return
		}
	}
}

// StartBackendTCPListener starts listening on 127.0.0.1:internalPort for raw TCP tunnel backend (gateway TCPRoute forwards here).
func StartBackendTCPListener(internalPort int) {
	backendTCPListenersMu.Lock()
	defer backendTCPListenersMu.Unlock()
	if _, ok := backendTCPListeners[internalPort]; ok {
		return
	}
	addr := fmt.Sprintf("127.0.0.1:%d", internalPort)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		log.Printf("tunnel_server: backend TCP listen %s: %v", addr, err)
		return
	}
	backendTCPListeners[internalPort] = ln
	log.Printf("tunnel_server: backend TCP listening on %s", addr)
	go backendTCPAcceptLoop(internalPort, ln)
}

// StopBackendTCPListener stops the raw TCP backend listener for the given internal port.
func StopBackendTCPListener(internalPort int) {
	backendTCPListenersMu.Lock()
	ln, ok := backendTCPListeners[internalPort]
	if ok {
		delete(backendTCPListeners, internalPort)
	}
	backendTCPListenersMu.Unlock()
	if ok && ln != nil {
		_ = ln.Close()
		log.Printf("tunnel_server: backend TCP stopped port %d", internalPort)
	}
}

func backendTCPAcceptLoop(internalPort int, ln net.Listener) {
	for {
		backendConn, err := ln.Accept()
		if err != nil {
			return
		}
		go handleBackendTCPConnection(internalPort, backendConn)
	}
}

func handleBackendTCPConnection(internalPort int, backendConn net.Conn) {
	defer backendConn.Close()
	d := GetDomainByInternalTCPPort(internalPort)
	if d == nil {
		return
	}
	handleBackendTCPStream(d, backendConn, "tcp")
}

func stopAllBackendTCPListeners() {
	backendTCPListenersMu.Lock()
	list := make(map[int]net.Listener)
	for p, ln := range backendTCPListeners {
		list[p] = ln
	}
	backendTCPListeners = make(map[int]net.Listener)
	backendTCPListenersMu.Unlock()
	for _, ln := range list {
		if ln != nil {
			_ = ln.Close()
		}
	}
}

func allocateStreamID(c *Client) uint32 {
	clientNextStreamIDMu.Lock()
	defer clientNextStreamIDMu.Unlock()
	id := clientNextStreamID[c]
	clientNextStreamID[c] = id + 1
	return id
}

func closeStream(key streamKey) {
	streamsMu.Lock()
	st, ok := streams[key]
	if ok {
		delete(streams, key)
		if st.backend != nil {
			_ = st.backend.Close()
		}
	}
	streamsMu.Unlock()
}

func closeStreamsForClient(c *Client) {
	streamsMu.Lock()
	var toClose []streamKey
	for k := range streams {
		if k.client == c {
			toClose = append(toClose, k)
		}
	}
	for _, k := range toClose {
		if st := streams[k]; st != nil && st.backend != nil {
			_ = st.backend.Close()
		}
		delete(streams, k)
	}
	streamsMu.Unlock()
	udpStreamsMu.Lock()
	for k := range udpStreams {
		if k.client == c {
			delete(udpStreams, k)
		}
	}
	for addr, k := range udpStreamByAddr {
		if k.client == c {
			delete(udpStreamByAddr, addr)
		}
	}
	udpStreamsMu.Unlock()
	clientNextStreamIDMu.Lock()
	delete(clientNextStreamID, c)
	clientNextStreamIDMu.Unlock()
}

func closeAllStreams() {
	streamsMu.Lock()
	for _, st := range streams {
		if st != nil && st.backend != nil {
			_ = st.backend.Close()
		}
	}
	streams = make(map[streamKey]*stream)
	streamsMu.Unlock()
	closeAllUDPStreams()
	clientNextStreamIDMu.Lock()
	clientNextStreamID = make(map[*Client]uint32)
	clientNextStreamIDMu.Unlock()
}

func closeAllUDPStreams() {
	udpStreamsMu.Lock()
	udpStreams = make(map[streamKey]*udpStream)
	udpStreamByAddr = make(map[string]streamKey)
	udpStreamsMu.Unlock()
}

// --- Backend UDP listeners (3.4: gateway UDP route -> 127.0.0.1:port, we accept and forward to client) ---

const udpBackendBufSize = 64 * 1024

// StartBackendUDPListener starts listening on UDP 127.0.0.1:port for tunnel backend (gateway forwards UDP here).
func StartBackendUDPListener(port int) {
	backendUDPConnsMu.Lock()
	defer backendUDPConnsMu.Unlock()
	if _, ok := backendUDPConns[port]; ok {
		return
	}
	addr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port}
	conn, err := net.ListenUDP("udp", addr)
	if err != nil {
		log.Printf("tunnel_server: backend UDP listen %s: %v", addr, err)
		return
	}
	backendUDPConns[port] = conn
	log.Printf("tunnel_server: backend UDP listening on %s", addr)
	go backendUDPReadLoop(port, conn)
}

// StopBackendUDPListener stops the UDP backend for the given port.
func StopBackendUDPListener(port int) {
	backendUDPConnsMu.Lock()
	conn, ok := backendUDPConns[port]
	if ok {
		delete(backendUDPConns, port)
	}
	backendUDPConnsMu.Unlock()
	if ok && conn != nil {
		_ = conn.Close()
		log.Printf("tunnel_server: backend UDP stopped port %d", port)
	}
}

func stopAllBackendUDPListeners() {
	backendUDPConnsMu.Lock()
	list := make(map[int]*net.UDPConn)
	for p, c := range backendUDPConns {
		list[p] = c
	}
	backendUDPConns = make(map[int]*net.UDPConn)
	backendUDPConnsMu.Unlock()
	for _, c := range list {
		if c != nil {
			_ = c.Close()
		}
	}
}

func backendUDPReadLoop(port int, conn *net.UDPConn) {
	buf := make([]byte, udpBackendBufSize)
	for {
		n, clientAddr, err := conn.ReadFromUDP(buf)
		if err != nil {
			return
		}
		if n == 0 {
			continue
		}
		packet := make([]byte, n)
		copy(packet, buf[:n])
		go handleBackendUDPPacket(port, clientAddr, packet)
	}
}

func handleBackendUDPPacket(internalPort int, clientAddr *net.UDPAddr, packet []byte) {
	d := GetDomainByInternalUDPPort(internalPort)
	if d == nil {
		return
	}
	client := GetClientByDomain(d.FullDomain)
	if client == nil {
		return
	}
	addrKey := fmt.Sprintf("%d:%s", internalPort, clientAddr.String())
	udpStreamsMu.Lock()
	sk, exists := udpStreamByAddr[addrKey]
	if !exists {
		if client.udpStreams >= maxUDPStreamsPerClient {
			udpStreamsMu.Unlock()
			return
		}
		client.udpStreams++
		streamID := allocateStreamID(client)
		sk = streamKey{client: client, streamID: streamID}
		udpStreams[sk] = &udpStream{clientAddr: clientAddr, port: internalPort}
		udpStreamByAddr[addrKey] = sk
	}
	udpStreamsMu.Unlock()
	if err := writeDataFrameToClient(client, sk.streamID, protocolUDP, packet); err != nil {
		return
	}
}
