package vpn_server

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"golang.zx2c4.com/wireguard/tun"
)

type fakeTUN struct {
	toRead  [][]byte
	written [][]byte
}

func (f *fakeTUN) File() *os.File           { return nil }
func (f *fakeTUN) MTU() (int, error)        { return 1420, nil }
func (f *fakeTUN) Name() (string, error)    { return "utun-test", nil }
func (f *fakeTUN) Events() <-chan tun.Event { return nil }
func (f *fakeTUN) Close() error             { return nil }
func (f *fakeTUN) BatchSize() int           { return 4 }
func (f *fakeTUN) Read(bufs [][]byte, sizes []int, offset int) (int, error) {
	n := 0
	for ; n < len(f.toRead) && n < len(bufs); n++ {
		sizes[n] = copy(bufs[n][offset:], f.toRead[n])
	}
	return n, nil
}
func (f *fakeTUN) Write(bufs [][]byte, offset int) (int, error) {
	for _, b := range bufs {
		f.written = append(f.written, append([]byte(nil), b[offset:]...))
	}
	return len(bufs), nil
}

func TestTappedTUNSeesPacketsAtTheRightOffset(t *testing.T) {
	type seen struct {
		server     uint
		fromClient bool
		pkt        string
	}
	var got []seen
	SetPacketTap(func(serverID uint, fromClient bool, pkt []byte) {
		got = append(got, seen{serverID, fromClient, string(pkt)})
	})
	defer SetPacketTap(nil)

	const off = 16
	dev := &fakeTUN{toRead: [][]byte{[]byte("to-peer-1"), []byte("to-peer-2")}}
	tt := &tappedTUN{Device: dev, serverID: 3}

	bufs := [][]byte{make([]byte, 64), make([]byte, 64)}
	sizes := make([]int, 2)
	n, err := tt.Read(bufs, sizes, off)
	assert.NoError(t, err)
	assert.Equal(t, 2, n)

	out := make([]byte, off+len("from-peer"))
	copy(out[off:], "from-peer")
	_, err = tt.Write([][]byte{out}, off)
	assert.NoError(t, err)

	assert.Equal(t, []seen{{3, false, "to-peer-1"}, {3, false, "to-peer-2"}, {3, true, "from-peer"}}, got)
	assert.Equal(t, [][]byte{[]byte("from-peer")}, dev.written, "packets still reach the device unchanged")

	SetPacketTap(nil)
	got = nil
	_, _ = tt.Read(bufs, sizes, off)
	assert.Empty(t, got, "no tap installed, nothing observed")
}
