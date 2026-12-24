package packet_capture

import (
	"encoding/binary"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func ipv4Packet(src, dst [4]byte, payload int) []byte {
	p := make([]byte, 20+payload)
	p[0] = 0x45
	copy(p[12:16], src[:])
	copy(p[16:20], dst[:])
	return p
}

// readPcap parses a classic pcap file and returns its link type and records.
func readPcap(t *testing.T, path string) (uint32, [][]byte) {
	t.Helper()
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(b), pcapHeaderLen)
	require.Equal(t, uint32(0xa1b2c3d4), binary.LittleEndian.Uint32(b[0:]))
	link := binary.LittleEndian.Uint32(b[20:])
	var recs [][]byte
	for off := pcapHeaderLen; off < len(b); {
		require.GreaterOrEqual(t, len(b)-off, recordHdrLen)
		incl := int(binary.LittleEndian.Uint32(b[off+8:]))
		orig := int(binary.LittleEndian.Uint32(b[off+12:]))
		require.Equal(t, incl, orig)
		off += recordHdrLen
		recs = append(recs, b[off:off+incl])
		off += incl
	}
	return link, recs
}

func TestCaptureRecordsOnlyThatPeerOnThatServer(t *testing.T) {
	m, err := newManager(t.TempDir())
	require.NoError(t, err)

	c, err := m.Start(StartOptions{ServerID: 1, UserID: 5, Username: "phone", ClientIP: "10.8.0.5/32"})
	require.NoError(t, err)
	assert.True(t, c.Active)

	peer := [4]byte{10, 8, 0, 5}
	other := [4]byte{10, 8, 0, 6}
	web := [4]byte{93, 184, 216, 34}

	m.observe(1, true, ipv4Packet(peer, web, 10))  // peer -> internet
	m.observe(1, false, ipv4Packet(web, peer, 20)) // internet -> peer
	m.observe(1, true, ipv4Packet(other, web, 30)) // another peer
	m.observe(2, true, ipv4Packet(peer, web, 40))  // same address, other server
	m.observe(1, false, ipv4Packet(peer, web, 50)) // wrong direction for the source match
	m.observe(1, true, []byte{0x60})               // truncated IPv6

	stopped, err := m.Stop(c.ID)
	require.NoError(t, err)
	assert.Equal(t, "manual", stopped.StopReason)
	assert.EqualValues(t, 2, stopped.Packets)

	path, err := m.FilePath(c.ID)
	require.NoError(t, err)
	link, recs := readPcap(t, path)
	assert.EqualValues(t, linkTypeRaw, link)
	require.Len(t, recs, 2)
	assert.Len(t, recs[0], 30)
	assert.Len(t, recs[1], 40)

	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm(), "capture files hold user traffic")

	list := m.List()
	require.Len(t, list, 1)
	assert.False(t, list[0].Active)
	assert.Equal(t, info.Size(), list[0].Bytes)
}

func TestCaptureStopsAtSizeAndTimeLimits(t *testing.T) {
	m, err := newManager(t.TempDir())
	require.NoError(t, err)
	now := time.Now()
	m.now = func() time.Time { return now }

	peer := [4]byte{10, 8, 0, 5}
	web := [4]byte{1, 1, 1, 1}

	small, err := m.Start(StartOptions{ServerID: 1, UserID: 5, ClientIP: "10.8.0.5", MaxBytes: pcapHeaderLen + 3*(recordHdrLen+100)})
	require.NoError(t, err)
	for i := 0; i < 10; i++ {
		m.observe(1, true, ipv4Packet(peer, web, 80)) // 100-byte packets
	}
	list := m.List()
	require.Len(t, list, 1)
	assert.False(t, list[0].Active)
	assert.Equal(t, "size", list[0].StopReason)
	assert.EqualValues(t, 3, list[0].Packets)
	require.NoError(t, m.Delete(small.ID))
	assert.Empty(t, m.List())

	timed, err := m.Start(StartOptions{ServerID: 1, UserID: 5, ClientIP: "10.8.0.5", Duration: time.Minute})
	require.NoError(t, err)
	now = now.Add(2 * time.Minute)
	m.tick()
	list = m.List()
	require.Len(t, list, 1)
	assert.Equal(t, timed.ID, list[0].ID)
	assert.Equal(t, "duration", list[0].StopReason)
}

func TestCaptureRejectsBadInputAndPaths(t *testing.T) {
	m, err := newManager(t.TempDir())
	require.NoError(t, err)

	_, err = m.Start(StartOptions{ServerID: 1, UserID: 1, ClientIP: "not-an-ip"})
	assert.Error(t, err)

	for _, id := range []string{"../../etc/passwd", "x", "20261224-000000-u1/../a"} {
		_, err := m.FilePath(id)
		assert.ErrorIs(t, err, ErrNotFound, id)
		assert.ErrorIs(t, m.Delete(id), ErrNotFound, id)
	}

	for i := 0; i < maxActive; i++ {
		_, err := m.Start(StartOptions{ServerID: 1, UserID: uint(i + 1), ClientIP: "10.8.0.9"})
		require.NoError(t, err)
	}
	_, err = m.Start(StartOptions{ServerID: 1, UserID: 99, ClientIP: "10.8.0.9"})
	assert.ErrorIs(t, err, ErrTooMany)
}
