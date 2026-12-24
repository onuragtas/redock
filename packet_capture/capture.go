// Package packet_capture records a VPN peer's raw IP traffic to pcap files
// that open in Wireshark: every packet as the peer sees it, encrypted or
// not, without needing the traffic inspector's certificate. Packets come from
// vpn_server's TUN tap; files live under <data>/pcap and are admin-only.
package packet_capture

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"redock/vpn_server"
)

const (
	DefaultDuration = 15 * time.Minute
	MaxDuration     = 24 * time.Hour
	DefaultMaxBytes = 100 << 20
	MaxMaxBytes     = 1 << 30
	// maxStoredBytes caps all capture files together; a new capture is
	// refused past it until old ones are deleted.
	maxStoredBytes = 4 << 30
	maxActive      = 8

	pcapHeaderLen = 24
	recordHdrLen  = 16
	linkTypeRaw   = 101 // LINKTYPE_RAW: packets start with the IPv4/IPv6 header
	snapLen       = 65535
)

// Capture describes one recording, running or finished.
type Capture struct {
	ID         string     `json:"id"`
	ServerID   uint       `json:"server_id"`
	UserID     uint       `json:"user_id"`
	Username   string     `json:"username"`
	ClientIP   string     `json:"client_ip"`
	StartedAt  time.Time  `json:"started_at"`
	EndsAt     time.Time  `json:"ends_at"`
	StoppedAt  *time.Time `json:"stopped_at,omitempty"`
	StopReason string     `json:"stop_reason,omitempty"` // manual, duration, size, error, shutdown
	MaxBytes   int64      `json:"max_bytes"`
	Packets    int64      `json:"packets"`
	Bytes      int64      `json:"bytes"` // file size, headers included
	Active     bool       `json:"active"`
}

type activeCapture struct {
	mu   sync.Mutex
	meta Capture
	ip   net.IP // 4 or 16 bytes
	f    *os.File
	w    *bufio.Writer
	done bool
}

type Manager struct {
	dir string
	now func() time.Time

	mu     sync.RWMutex
	active map[string]*activeCapture
	stop   chan struct{}
}

var (
	manager *Manager
	idRe    = regexp.MustCompile(`^[0-9]{8}-[0-9]{6}-u[0-9]+(-[0-9]+)?$`)

	ErrNotFound   = errors.New("capture not found")
	ErrTooMany    = errors.New("too many captures running")
	ErrDiskBudget = errors.New("stored captures use too much disk; delete old ones first")
)

// Init creates the capture directory and installs the VPN packet tap.
func Init(dataDir string) {
	m, err := newManager(filepath.Join(dataDir, "pcap"))
	if err != nil {
		log.Printf("⚠️  packet capture disabled: %v", err)
		return
	}
	manager = m
	vpn_server.SetPacketTap(m.observe)
	go m.loop()
}

// GetManager returns nil when packet capture failed to initialize.
func GetManager() *Manager { return manager }

func newManager(dir string) (*Manager, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	_ = os.Chmod(dir, 0o700)
	return &Manager{dir: dir, now: time.Now, active: make(map[string]*activeCapture), stop: make(chan struct{})}, nil
}

// StartOptions selects what to record.
type StartOptions struct {
	ServerID uint
	UserID   uint
	Username string
	ClientIP string // the peer's tunnel address (CIDR suffix allowed)
	Duration time.Duration
	MaxBytes int64
}

func (m *Manager) Start(opt StartOptions) (*Capture, error) {
	ipStr := opt.ClientIP
	if i := strings.IndexByte(ipStr, '/'); i >= 0 {
		ipStr = ipStr[:i]
	}
	ip := net.ParseIP(strings.TrimSpace(ipStr))
	if ip == nil {
		return nil, fmt.Errorf("user has no valid tunnel address")
	}
	if v4 := ip.To4(); v4 != nil {
		ip = v4
	}
	if opt.Duration <= 0 {
		opt.Duration = DefaultDuration
	}
	if opt.Duration > MaxDuration {
		opt.Duration = MaxDuration
	}
	if opt.MaxBytes <= 0 {
		opt.MaxBytes = DefaultMaxBytes
	}
	if opt.MaxBytes > MaxMaxBytes {
		opt.MaxBytes = MaxMaxBytes
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.active) >= maxActive {
		return nil, ErrTooMany
	}
	if m.storedBytes() >= maxStoredBytes {
		return nil, ErrDiskBudget
	}

	now := m.now()
	id := fmt.Sprintf("%s-u%d", now.UTC().Format("20060102-150405"), opt.UserID)
	for n := 2; m.exists(id); n++ {
		id = fmt.Sprintf("%s-u%d-%d", now.UTC().Format("20060102-150405"), opt.UserID, n)
	}
	f, err := os.OpenFile(m.pcapPath(id), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	w := bufio.NewWriterSize(f, 256<<10)
	if _, err := w.Write(pcapGlobalHeader()); err != nil {
		f.Close()
		os.Remove(m.pcapPath(id))
		return nil, err
	}
	ac := &activeCapture{
		meta: Capture{
			ID: id, ServerID: opt.ServerID, UserID: opt.UserID, Username: opt.Username,
			ClientIP: ip.String(), StartedAt: now, EndsAt: now.Add(opt.Duration),
			MaxBytes: opt.MaxBytes, Bytes: pcapHeaderLen, Active: true,
		},
		ip: ip, f: f, w: w,
	}
	if err := m.writeMeta(ac.meta); err != nil {
		f.Close()
		os.Remove(m.pcapPath(id))
		return nil, err
	}
	m.active[id] = ac
	meta := ac.meta
	return &meta, nil
}

// Stop ends a running capture.
func (m *Manager) Stop(id string) (*Capture, error) {
	m.mu.Lock()
	ac, ok := m.active[id]
	if ok {
		delete(m.active, id)
	}
	m.mu.Unlock()
	if !ok {
		return nil, ErrNotFound
	}
	meta := m.finish(ac, "manual")
	return &meta, nil
}

func (m *Manager) finish(ac *activeCapture, reason string) Capture {
	ac.mu.Lock()
	defer ac.mu.Unlock()
	if !ac.done {
		ac.done = true
		_ = ac.w.Flush()
		_ = ac.f.Close()
		t := m.now()
		ac.meta.StoppedAt = &t
		ac.meta.StopReason = reason
		ac.meta.Active = false
		_ = m.writeMeta(ac.meta)
	}
	return ac.meta
}

// observe is the vpn_server packet tap: it runs on the WireGuard data path,
// so it only matches addresses and appends to a buffered writer.
func (m *Manager) observe(serverID uint, fromClient bool, pkt []byte) {
	m.mu.RLock()
	if len(m.active) == 0 {
		m.mu.RUnlock()
		return
	}
	var full []*activeCapture
	for _, ac := range m.active {
		if ac.meta.ServerID != serverID || !packetMatches(pkt, ac.ip, fromClient) {
			continue
		}
		if !ac.append(m.now(), pkt) {
			full = append(full, ac)
		}
	}
	m.mu.RUnlock()
	for _, ac := range full {
		m.mu.Lock()
		_, still := m.active[ac.meta.ID]
		delete(m.active, ac.meta.ID)
		m.mu.Unlock()
		if still {
			m.finish(ac, "size")
		}
	}
}

// append writes one record; false means the size limit was reached.
func (ac *activeCapture) append(ts time.Time, pkt []byte) bool {
	ac.mu.Lock()
	defer ac.mu.Unlock()
	if ac.done {
		return true
	}
	incl := len(pkt)
	if incl > snapLen {
		incl = snapLen
	}
	if ac.meta.Bytes+int64(recordHdrLen+incl) > ac.meta.MaxBytes {
		return false
	}
	var hdr [recordHdrLen]byte
	binary.LittleEndian.PutUint32(hdr[0:], uint32(ts.Unix()))
	binary.LittleEndian.PutUint32(hdr[4:], uint32(ts.Nanosecond()/1000))
	binary.LittleEndian.PutUint32(hdr[8:], uint32(incl))
	binary.LittleEndian.PutUint32(hdr[12:], uint32(len(pkt)))
	if _, err := ac.w.Write(hdr[:]); err != nil {
		return false
	}
	if _, err := ac.w.Write(pkt[:incl]); err != nil {
		return false
	}
	ac.meta.Packets++
	ac.meta.Bytes += int64(recordHdrLen + incl)
	return true
}

// packetMatches reports whether pkt was sent by (fromClient) or to the peer.
func packetMatches(pkt []byte, ip net.IP, fromClient bool) bool {
	if len(pkt) < 1 {
		return false
	}
	switch pkt[0] >> 4 {
	case 4:
		if len(ip) != 4 || len(pkt) < 20 {
			return false
		}
		if fromClient {
			return net.IP(pkt[12:16]).Equal(ip)
		}
		return net.IP(pkt[16:20]).Equal(ip)
	case 6:
		if len(ip) != 16 || len(pkt) < 40 {
			return false
		}
		if fromClient {
			return net.IP(pkt[8:24]).Equal(ip)
		}
		return net.IP(pkt[24:40]).Equal(ip)
	}
	return false
}

// loop flushes buffers so a running capture can be downloaded, and ends
// captures whose time is up.
func (m *Manager) loop() {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-m.stop:
			return
		case <-t.C:
			m.tick()
		}
	}
}

func (m *Manager) tick() {
	now := m.now()
	var expired []*activeCapture
	m.mu.Lock()
	for id, ac := range m.active {
		if !now.Before(ac.meta.EndsAt) {
			expired = append(expired, ac)
			delete(m.active, id)
		}
	}
	running := make([]*activeCapture, 0, len(m.active))
	for _, ac := range m.active {
		running = append(running, ac)
	}
	m.mu.Unlock()
	for _, ac := range expired {
		m.finish(ac, "duration")
	}
	for _, ac := range running {
		ac.mu.Lock()
		if !ac.done {
			_ = ac.w.Flush()
		}
		ac.mu.Unlock()
	}
}

// Shutdown finishes every running capture (on service stop).
func (m *Manager) Shutdown() {
	m.mu.Lock()
	acs := make([]*activeCapture, 0, len(m.active))
	for id, ac := range m.active {
		acs = append(acs, ac)
		delete(m.active, id)
	}
	m.mu.Unlock()
	for _, ac := range acs {
		m.finish(ac, "shutdown")
	}
}

// List returns all captures, newest first.
func (m *Manager) List() []Capture {
	m.mu.RLock()
	live := make(map[string]Capture, len(m.active))
	for id, ac := range m.active {
		ac.mu.Lock()
		live[id] = ac.meta
		ac.mu.Unlock()
	}
	m.mu.RUnlock()

	entries, _ := os.ReadDir(m.dir)
	out := make([]Capture, 0, len(entries))
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || !idRe.MatchString(id) {
			continue
		}
		if c, ok := live[id]; ok {
			out = append(out, c)
			continue
		}
		c, err := m.readMeta(id)
		if err != nil {
			continue
		}
		if c.Active { // left running by a crash: the file is what was flushed
			c.Active = false
			c.StopReason = "interrupted"
		}
		if st, err := os.Stat(m.pcapPath(id)); err == nil {
			c.Bytes = st.Size()
		}
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].StartedAt.After(out[j].StartedAt) })
	return out
}

// FilePath returns the pcap path of a capture for download (flushed first
// if it is still running).
func (m *Manager) FilePath(id string) (string, error) {
	if !idRe.MatchString(id) {
		return "", ErrNotFound
	}
	m.mu.RLock()
	ac, ok := m.active[id]
	m.mu.RUnlock()
	if ok {
		ac.mu.Lock()
		if !ac.done {
			_ = ac.w.Flush()
		}
		ac.mu.Unlock()
	}
	p := m.pcapPath(id)
	if _, err := os.Stat(p); err != nil {
		return "", ErrNotFound
	}
	return p, nil
}

// Delete removes a capture, stopping it first if it is running.
func (m *Manager) Delete(id string) error {
	if !idRe.MatchString(id) {
		return ErrNotFound
	}
	if _, err := m.Stop(id); err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	if !m.exists(id) {
		return ErrNotFound
	}
	os.Remove(m.pcapPath(id))
	os.Remove(m.metaPath(id))
	return nil
}

func (m *Manager) pcapPath(id string) string { return filepath.Join(m.dir, id+".pcap") }
func (m *Manager) metaPath(id string) string { return filepath.Join(m.dir, id+".json") }

func (m *Manager) exists(id string) bool {
	_, err := os.Stat(m.metaPath(id))
	return err == nil
}

func (m *Manager) storedBytes() int64 {
	var total int64
	entries, _ := os.ReadDir(m.dir)
	for _, e := range entries {
		if info, err := e.Info(); err == nil {
			total += info.Size()
		}
	}
	return total
}

func (m *Manager) writeMeta(c Capture) error {
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	tmp := m.metaPath(c.ID) + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, m.metaPath(c.ID))
}

func (m *Manager) readMeta(id string) (Capture, error) {
	var c Capture
	b, err := os.ReadFile(m.metaPath(id))
	if err != nil {
		return c, err
	}
	err = json.Unmarshal(b, &c)
	return c, err
}

func pcapGlobalHeader() []byte {
	h := make([]byte, pcapHeaderLen)
	binary.LittleEndian.PutUint32(h[0:], 0xa1b2c3d4) // microsecond timestamps
	binary.LittleEndian.PutUint16(h[4:], 2)
	binary.LittleEndian.PutUint16(h[6:], 4)
	binary.LittleEndian.PutUint32(h[16:], snapLen)
	binary.LittleEndian.PutUint32(h[20:], linkTypeRaw)
	return h
}
