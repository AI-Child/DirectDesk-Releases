package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"sync"
	"testing"
	"time"
)

// Integration fixture controlled by tests/embedded_video.py. Count only bytes
// crossing the substitute overlay transport, never inspect or store media.
type countingOverlay struct {
	loopStreamNetwork
	mu        sync.Mutex
	counts    map[string][2]int64
	rtspDelay time.Duration
}

type meteredSocket struct {
	net.Conn
	parent *countingOverlay
	id     string
}

func (n *countingOverlay) DialContext(ctx context.Context, proto, address string) (net.Conn, error) {
	if n.rtspDelay > 0 && proto == "tcp" && netip.MustParseAddrPort(address).Port() == streamTCP[2] {
		select {
		case <-time.After(n.rtspDelay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	c, err := n.loopStreamNetwork.DialContext(ctx, proto, address)
	if err != nil {
		return nil, err
	}
	return &meteredSocket{c, n, fmt.Sprintf("%s/%d", proto, netip.MustParseAddrPort(address).Port())}, nil
}

func (c *meteredSocket) count(i int, n int) {
	c.parent.mu.Lock()
	v := c.parent.counts[c.id]
	v[i] += int64(n)
	c.parent.counts[c.id] = v
	c.parent.mu.Unlock()
}

func (c *meteredSocket) Read(b []byte) (int, error) {
	n, e := c.Conn.Read(b)
	c.count(0, n)
	return n, e
}
func (c *meteredSocket) Write(b []byte) (int, error) {
	n, e := c.Conn.Write(b)
	c.count(1, n)
	return n, e
}
func (c *meteredSocket) CloseWrite() error {
	if w, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return w.CloseWrite()
	}
	return c.Conn.Close()
}

func TestStreamEngineFixture(t *testing.T) {
	if os.Getenv("DIRECTDESK_LOOPBACK_ENGINE_TEST") != "1" {
		t.Skip("video fixture only")
	}
	ctx := context.Background()
	n := &countingOverlay{loopStreamNetwork: loopStreamNetwork{netip.MustParseAddr("192.0.2.10")}, counts: map[string][2]int64{}}
	if os.Getenv("DIRECTDESK_TEST_SLOW_RTSP") == "1" {
		oldTCP, oldUDP := streamTCP, streamUDP
		t.Cleanup(func() { streamTCP, streamUDP = oldTCP, oldUDP })
		// Dedicated ports let this test run alongside the installed application.
		streamTCP = [3]uint16{38155, 38160, 38181}
		streamUDP = [3]uint16{38169, 38170, 38171}
		n.rtspDelay = 1900 * time.Millisecond
	}
	h, err := startStreamHost(ctx, n, n.overlay, nil, func(ip netip.Addr) (netip.Addr, bool) {
		return pairingAddress(testPeerPublicKey), ip == netip.MustParseAddr("127.0.0.1")
	})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	c, err := startStreamController(ctx, n, n.overlay)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	fmt.Println("FORWARDERS_READY")
	_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
	c.Close()
	h.Close()
	fmt.Print("COUNTERS ")
	_ = json.NewEncoder(io.Writer(os.Stdout)).Encode(n.counts)
}
