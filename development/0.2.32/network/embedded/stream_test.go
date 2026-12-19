package main

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"
)

const testPeerPublicKey = "AQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyA="

// Use kernel-assigned ports in this test process so building the helper never
// interrupts an installed DirectDesk instance that is sharing or viewing.
func usePrivateStreamPorts(t *testing.T) {
	t.Helper()
	originalTCP, originalUDP := streamTCP, streamUDP
	t.Cleanup(func() { streamTCP, streamUDP = originalTCP, originalUDP })
	for i := range streamTCP {
		tcp, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer tcp.Close()
		udp, err := net.ListenPacket("udp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer udp.Close()
		streamTCP[i] = streamAddr(tcp.Addr()).Port()
		streamUDP[i] = streamAddr(udp.LocalAddr()).Port()
	}
}

func TestPairingAddress(t *testing.T) {
	if ip := pairingAddress(testPeerPublicKey); ip.String() != "127.110.33.108" {
		t.Fatalf("unexpected alias %s", ip)
	}
	for _, invalid := range []string{"", "invalid", base64.StdEncoding.EncodeToString(make([]byte, 32)), testPeerPublicKey + "\n"} {
		if pairingAddress(invalid).IsValid() {
			t.Fatal("invalid key produced a source alias")
		}
	}
}

// The two independent loopback listeners stand in for two owned remote
// computers. Each returns a different marker so misrouting is observable.
type twoDesktopNetwork struct {
	loopStreamNetwork
	destinations map[netip.Addr]string
}

func TestStandbyNetworkChangeProtectsIncomingConnections(t *testing.T) {
	usePrivateStreamPorts(t)
	local := netip.MustParseAddr("192.0.2.24")
	network := loopStreamNetwork{overlay: local}
	host, err := startStreamHost(t.Context(), network, local, nil, func(netip.Addr) (netip.Addr, bool) {
		return netip.MustParseAddr("127.64.1.1"), true
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(host.Close)
	in, out := net.Pipe()
	defer out.Close()
	if !host.track(in) || host.closeIfIdle() {
		t.Fatal("active incoming connection was interrupted")
	}
	host.release(in)
	if host.closeIfIdle() {
		t.Fatal("a connection between handshake stages was interrupted")
	}
	host.mu.Lock()
	host.lastPeerActivity = time.Now().Add(-time.Minute)
	host.mu.Unlock()
	if !host.closeIfIdle() {
		t.Fatal("idle standby prevented route selection")
	}
	reopened, err := startStreamHost(t.Context(), network, local, nil, func(netip.Addr) (netip.Addr, bool) {
		return netip.MustParseAddr("127.64.1.1"), true
	})
	if err != nil {
		t.Fatal(err)
	}
	reopened.Close()
}

func (n twoDesktopNetwork) DialContext(ctx context.Context, proto, addr string) (net.Conn, error) {
	endpoint, err := netip.ParseAddrPort(addr)
	if err != nil || proto != "tcp" || endpoint.Port() != streamTCP[1] || n.destinations[endpoint.Addr()] == "" {
		return nil, fmt.Errorf("unknown test destination")
	}
	return (&net.Dialer{}).DialContext(ctx, "tcp4", n.destinations[endpoint.Addr()])
}

func TestTwoControllersDisconnectOnlySelectedDevice(t *testing.T) {
	usePrivateStreamPorts(t)
	network := twoDesktopNetwork{destinations: make(map[netip.Addr]string)}
	l := link{viewers: make(map[string]controllerSession)}
	defer l.disconnect()
	for i, id := range []string{"office", "studio"} {
		remote := netip.AddrFrom4([4]byte{192, 0, 2, byte(i + 12)})
		backend, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { backend.Close() })
		network.destinations[remote] = backend.Addr().String()
		go func() {
			for {
				c, err := backend.Accept()
				if err != nil {
					return
				}
				_, _ = io.WriteString(c, id)
				c.Close()
			}
		}()
		addr := controllerAddress(netip.AddrFrom4([4]byte{127, 66, 1, byte(i + 3)}))
		f, err := startStreamControllerAt(t.Context(), network, remote, addr)
		if err != nil {
			t.Fatal(err)
		}
		l.viewers[id] = controllerSession{forwarder: f, address: addr}
	}
	read := func(id string) {
		t.Helper()
		c, err := net.DialTimeout("tcp4", netip.AddrPortFrom(l.viewers[id].address, streamTCP[1]).String(), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		c.SetReadDeadline(time.Now().Add(time.Second))
		reply := make([]byte, len(id))
		if _, err := io.ReadFull(c, reply); err != nil || string(reply) != id {
			t.Fatalf("wrong peer on %s", id)
		}
	}
	read("office")
	read("studio")
	closed := l.viewers["office"].address
	l.disconnectPeer("office")
	if c, err := net.DialTimeout("tcp4", netip.AddrPortFrom(closed, streamTCP[1]).String(), time.Second); err == nil {
		c.Close()
		t.Fatal("closed peer still reachable")
	}
	read("studio")
	if len(l.viewers) != 1 {
		t.Fatal("sibling connection lost")
	}
	if f, err := startStreamControllerAt(t.Context(), network, netip.MustParseAddr("192.0.2.12"), netip.MustParseAddr("0.0.0.0")); f != nil || err == nil {
		t.Fatal("non-loopback bridge accepted")
	}
}

// The engine substitute translates one TEST-NET overlay IP to a second
// loopback alias. All application traffic still traverses real OS sockets.
type loopStreamNetwork struct {
	overlay netip.Addr
}

type logicalStreamListener struct {
	net.Listener
	advertised net.Addr
}

func (l logicalStreamListener) Addr() net.Addr { return l.advertised }

type logicalStreamPacket struct {
	net.PacketConn
	advertised net.Addr
}

func (p logicalStreamPacket) LocalAddr() net.Addr { return p.advertised }

func (n loopStreamNetwork) translate(addr string) (string, error) {
	a, err := netip.ParseAddrPort(addr)
	if err != nil || a.Addr() != n.overlay {
		return "", fmt.Errorf("unexpected overlay endpoint")
	}
	return netip.AddrPortFrom(netip.MustParseAddr("127.0.0.3"), a.Port()).String(), nil
}

func (n loopStreamNetwork) ListenTCP(addr string) (net.Listener, error) {
	local, err := n.translate(addr)
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp4", local)
	if err != nil {
		return nil, err
	}
	return logicalStreamListener{ln, net.TCPAddrFromAddrPort(netip.MustParseAddrPort(addr))}, nil
}

func (n loopStreamNetwork) ListenUDP(addr string) (net.PacketConn, error) {
	local, err := n.translate(addr)
	if err != nil {
		return nil, err
	}
	pc, err := net.ListenPacket("udp4", local)
	if err != nil {
		return nil, err
	}
	return logicalStreamPacket{pc, net.UDPAddrFromAddrPort(netip.MustParseAddrPort(addr))}, nil
}

func (n loopStreamNetwork) DialContext(ctx context.Context, proto, addr string) (net.Conn, error) {
	local, err := n.translate(addr)
	if err != nil {
		return nil, err
	}
	return (&net.Dialer{}).DialContext(ctx, proto+"4", local)
}

func TestStreamForwarding(t *testing.T) {
	usePrivateStreamPorts(t)
	fixture := netip.MustParseAddr("127.191.255.250")
	viewerEndpoint := func(port uint16) string { return netip.AddrPortFrom(fixture, port).String() }
	netstack := loopStreamNetwork{netip.MustParseAddr("192.0.2.10")}
	tcpApp, err := net.Listen("tcp4", netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), streamTCP[1]).String())
	if err != nil {
		t.Fatal(err)
	}
	defer tcpApp.Close()
	var tcpBytes, udpBytes atomic.Int64
	alias := pairingAddress(testPeerPublicKey)
	go func() {
		for {
			c, err := tcpApp.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				if streamAddr(c.RemoteAddr()).Addr() != alias {
					return
				}
				var msg [256]byte
				for {
					n, err := c.Read(msg[:])
					if err != nil {
						return
					}
					tcpBytes.Add(int64(n))
					_, _ = c.Write(msg[:n])
				}
			}()
		}
	}()
	udpApp, err := net.ListenPacket("udp4", netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), streamUDP[0]).String())
	if err != nil {
		t.Fatal(err)
	}
	defer udpApp.Close()
	go func() {
		var msg [2048]byte
		for {
			n, sender, err := udpApp.ReadFrom(msg[:])
			if err != nil {
				return
			}
			if streamAddr(sender).Addr() != alias {
				continue
			}
			udpBytes.Add(int64(n))
			_, _ = udpApp.WriteTo(msg[:n], sender)
		}
	}()

	var authorized atomic.Bool
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var notices atomic.Int32
	notify := func(ip netip.Addr) {
		if ip == netip.MustParseAddr("127.0.0.1") {
			notices.Add(1)
		}
	}
	host, err := startStreamHost(ctx, netstack, netstack.overlay, notify, func(ip netip.Addr) (netip.Addr, bool) {
		return alias, authorized.Load() && ip == netip.MustParseAddr("127.0.0.1")
	})
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	controller, err := startStreamControllerAt(ctx, netstack, netstack.overlay, fixture)
	if err != nil {
		t.Fatal(err)
	}
	defer controller.Close()
	dial := func(proto, address string) net.Conn {
		t.Helper()
		c, err := net.DialTimeout(proto, address, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	transmit := func(c net.Conn, msg string) bool {
		_ = c.SetDeadline(time.Now().Add(400 * time.Millisecond))
		if _, err := io.WriteString(c, msg); err != nil {
			return false
		}
		reply := make([]byte, len(msg))
		_, err := io.ReadFull(c, reply)
		return err == nil && string(reply) == msg
	}
	deniedTCP := dial("tcp4", viewerEndpoint(streamTCP[1]))
	udp1 := dial("udp4", viewerEndpoint(streamUDP[0]))
	if transmit(deniedTCP, "denied") || transmit(udp1, "denied") || tcpBytes.Load()+udpBytes.Load() != 0 {
		t.Fatal("unapproved source reached the application")
	}
	authorized.Store(true)
	tcp := dial("tcp4", viewerEndpoint(streamTCP[1]))
	udp2 := dial("udp4", viewerEndpoint(streamUDP[0]))
	if !transmit(tcp, "authorized tcp") || !transmit(udp1, "first udp endpoint") || !transmit(udp2, "second udp endpoint") {
		t.Fatal("TCP/UDP roundtrip failed")
	}
	// Read replies in reverse order. Sharing a single remote UDP flow would
	// otherwise misdeliver packets to the most recent client.
	_, _ = io.WriteString(udp1, "one")
	_, _ = io.WriteString(udp2, "two")
	for _, pair := range []struct {
		c        net.Conn
		expected string
	}{{udp2, "two"}, {udp1, "one"}} {
		var msg [3]byte
		if _, err = io.ReadFull(pair.c, msg[:]); err != nil || string(msg[:]) != pair.expected {
			t.Fatal("UDP clients received another socket's payload")
		}
	}
	if c, err := net.DialTimeout("tcp4", viewerEndpoint(47990), 200*time.Millisecond); err == nil {
		_ = c.Close()
		t.Fatal("unexpected management port listener")
	}
	if notices.Load() != 0 {
		t.Fatal("discovery or short packets triggered a notice")
	}
	for _, c := range []net.Conn{udp1, udp2} {
		if !transmit(c, "synthetic video packet with at least 32 bytes") {
			t.Fatal("video echo failed")
		}
	}
	until := time.Now().Add(time.Second)
	for notices.Load() == 0 && time.Now().Before(until) {
		time.Sleep(time.Millisecond)
	}
	if notices.Load() != 1 {
		t.Fatalf("same controller: got %d notices without a route-test listener", notices.Load())
	}
	authorized.Store(false)
	time.Sleep(1200 * time.Millisecond)
	before := tcpBytes.Load() + udpBytes.Load()
	if transmit(tcp, "revoked") || transmit(udp2, "revoked") || tcpBytes.Load()+udpBytes.Load() != before {
		t.Fatal("revoked source continued to access application")
	}
	cancel()
	for _, closed := range []<-chan struct{}{host.done, controller.done} {
		select {
		case <-closed:
		case <-time.After(3 * time.Second):
			t.Fatal("cancellation did not release active forwarders")
		}
	}
}

func TestStreamCollisionRollsBack(t *testing.T) {
	usePrivateStreamPorts(t)
	fixture := netip.MustParseAddr("127.191.255.251")
	occupied, err := net.ListenPacket("udp4", netip.AddrPortFrom(fixture, streamUDP[1]).String())
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	n := loopStreamNetwork{netip.MustParseAddr("192.0.2.10")}
	if f, err := startStreamControllerAt(context.Background(), n, n.overlay, fixture); err == nil {
		f.Close()
		t.Fatal("occupied UDP port was taken")
	}
	ln, err := net.Listen("tcp4", netip.AddrPortFrom(fixture, streamTCP[0]).String())
	if err != nil {
		t.Fatal("partial TCP reservations survived startup failure", err)
	}
	ln.Close()
	var marker = []byte("existing owner")
	conn, err := net.Dial("udp4", occupied.LocalAddr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, _ = conn.Write(marker)
	buf := make([]byte, 256)
	_ = occupied.SetReadDeadline(time.Now().Add(time.Second))
	count, _, err := occupied.ReadFrom(buf)
	if err != nil || string(buf[:count]) != string(marker) {
		t.Fatal("existing socket owner was disrupted")
	}
}

func TestIncomingDesktopNoticeTracksControllersIndependently(t *testing.T) {
	var seen []netip.Addr
	a, b := netip.MustParseAddr("100.64.0.2"), netip.MustParseAddr("100.64.0.3")
	f := streamForwarder{videoPeers: make(map[netip.Addr]int), onFirstVideo: func(ip netip.Addr) { seen = append(seen, ip) }}
	f.markDesktopVideo(a, 1)
	f.markDesktopVideo(a, 1)
	f.markDesktopVideo(b, 1)
	f.markDesktopVideo(a, -1)
	f.markDesktopVideo(a, -1)
	f.markDesktopVideo(a, 1)
	if len(seen) != 3 || seen[0] != a || seen[1] != b || seen[2] != a {
		t.Fatal(seen)
	}
}
