package vpn_server

import (
	"sync/atomic"

	"golang.zx2c4.com/wireguard/tun"
)

// PacketTapFunc receives every IP packet that crosses a VPN server's TUN
// device: fromClient is true for a packet a peer sent (already decrypted,
// on its way to the host), false for one going back to a peer. pkt is only
// valid during the call and must not be retained.
type PacketTapFunc func(serverID uint, fromClient bool, pkt []byte)

var packetTap atomic.Pointer[PacketTapFunc]

// SetPacketTap installs (or, with nil, removes) the packet observer. With
// none installed the TUN path costs one atomic load per batch.
func SetPacketTap(f PacketTapFunc) {
	if f == nil {
		packetTap.Store(nil)
		return
	}
	packetTap.Store(&f)
}

// tappedTUN hands every packet to the installed tap before wireguard-go
// reads it from, or after it writes it to, the real device. Packets are
// observed as the peer sees them: individual IP packets, before the Linux
// TUN offload coalesces writes.
type tappedTUN struct {
	tun.Device
	serverID uint
}

func (t *tappedTUN) Read(bufs [][]byte, sizes []int, offset int) (int, error) {
	n, err := t.Device.Read(bufs, sizes, offset)
	if p := packetTap.Load(); p != nil {
		for i := 0; i < n; i++ {
			(*p)(t.serverID, false, bufs[i][offset:offset+sizes[i]])
		}
	}
	return n, err
}

func (t *tappedTUN) Write(bufs [][]byte, offset int) (int, error) {
	if p := packetTap.Load(); p != nil {
		for _, b := range bufs {
			if len(b) > offset {
				(*p)(t.serverID, true, b[offset:])
			}
		}
	}
	return t.Device.Write(bufs, offset)
}
