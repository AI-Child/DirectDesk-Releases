package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// *embed.Client implements this interface in userspace networking mode.
type streamNetwork interface {
	DialContext(context.Context, string, string) (net.Conn, error)
	ListenTCP(string) (net.Listener, error)
	ListenUDP(string) (net.PacketConn, error)
}

var streamTCP = [...]uint16{47984, 47989, 48010}
var streamUDP = [...]uint16{47998, 47999, 48000}

const streamLoop = "127.0.0.2"
const udpIdle = 90 * time.Second
const videoReceiveBuffer = 512 << 10

var pairingRange = netip.MustParsePrefix("127.64.0.0/10")
var controllerRange = netip.MustParsePrefix("127.128.0.0/10")

func controllerAddress(alias netip.Addr) netip.Addr {
	if !pairingRange.Contains(alias) {
		return netip.Addr{}
	}
	octets := alias.As4()
	octets[1] = 128 | (octets[1] & 63)
	return netip.AddrFrom4(octets)
}

// The directory must additionally reject aliases shared by different keys.
// An alias labels a local socket; the overlay and account checks authenticate it.
func pairingAddress(peerPublicKey string) netip.Addr {
	key, err := base64.StdEncoding.Strict().DecodeString(peerPublicKey)
	if err != nil || len(key) != 32 || base64.StdEncoding.EncodeToString(key) != peerPublicKey {
		return netip.Addr{}
	}
	var fixed [32]byte
	copy(fixed[:], key)
	if fixed == [32]byte{} {
		return netip.Addr{}
	}
	digest := sha256.Sum256(key)
	return netip.AddrFrom4([4]byte{127, 64 | (digest[0] & 63), digest[1], digest[2]})
}

var desktopStreamClock = time.Now()

type streamForwarder struct {
	lastVideo        atomic.Int64
	ctx              context.Context
	cancel           context.CancelFunc
	done             chan struct{}
	mu               sync.Mutex
	resources        map[io.Closer]bool
	lastPeerActivity time.Time
	listeners        int
	onFirstVideo     func(netip.Addr)
	videoPeers       map[netip.Addr]int
	pathReservations map[netip.Addr]*desktopPathReservation
	workers          sync.WaitGroup
	tcpSlots         chan struct{}
	dial             func(context.Context, string, string, netip.Addr) (net.Conn, error)
	target           netip.Addr
	sourceFor        func(netip.Addr) (netip.Addr, bool)
	directoryPending atomic.Bool
}

// remote must come from the currently selected, account-authorized device.
func startStreamController(ctx context.Context, n streamNetwork, remote netip.Addr) (*streamForwarder, error) {
	return startStreamControllerAt(ctx, n, remote, netip.MustParseAddr(streamLoop))
}

func startStreamControllerAt(ctx context.Context, n streamNetwork, remote, bind netip.Addr) (*streamForwarder, error) {
	if n == nil || !streamOverlayIP(remote) || (bind != netip.MustParseAddr(streamLoop) && !controllerRange.Contains(bind)) {
		return nil, errors.New("invalid selected overlay peer")
	}
	lc := &net.ListenConfig{}
	return startStream(ctx, bind, remote, nil, func(ip netip.Addr) (netip.Addr, bool) { return bind, ip.IsLoopback() },
		func(a string) (net.Listener, error) { return lc.Listen(ctx, "tcp4", a) },
		func(a string) (net.PacketConn, error) { return lc.ListenPacket(ctx, "udp4", a) },
		func(ctx context.Context, netw, addr string, _ netip.Addr) (net.Conn, error) {
			return n.DialContext(ctx, netw, addr)
		}, nil)
}

func desktopRoutePort() uint16 { return streamTCP[1] + 22 }

func (f *streamForwarder) markDesktopVideo(ip netip.Addr, change int) {
	f.mu.Lock()
	count := f.videoPeers[ip] + change
	if count == 0 {
		delete(f.videoPeers, ip)
	} else {
		f.videoPeers[ip] = count
	}
	notify := f.onFirstVideo
	f.mu.Unlock()
	if count == 1 && change == 1 && notify != nil {
		notify(ip)
	}
}
func streamOverlayIP(ip netip.Addr) bool {
	return ip.Is4() && ip.IsGlobalUnicast() && ip.As4()[0] != 0
}

func startStream(parent context.Context, bind, dest netip.Addr, notify func(netip.Addr), sourceFor func(netip.Addr) (netip.Addr, bool),
	listen func(string) (net.Listener, error), packet func(string) (net.PacketConn, error),
	dial func(context.Context, string, string, netip.Addr) (net.Conn, error), acceptTrial func(*streamForwarder, net.Listener)) (*streamForwarder, error) {
	ctx, cancel := context.WithCancel(parent)
	f := &streamForwarder{ctx: ctx, cancel: cancel, done: make(chan struct{}), resources: make(map[io.Closer]bool),
		tcpSlots: make(chan struct{}, 32), dial: dial, target: dest, sourceFor: sourceFor}
	f.onFirstVideo = notify
	if acceptTrial != nil || notify != nil {
		f.videoPeers = make(map[netip.Addr]int)
	}
	var starts []func()
	bindError := func(proto string, port uint16, err error) (*streamForwarder, error) {
		cancel()
		f.closeSockets()
		return nil, fmt.Errorf("stream listen %s %s:%d: %w", proto, bind, port, err)
	}
	// Reserve every port before processing any traffic. On a collision, unwind
	// only the sockets registered by this invocation.
	for _, port := range streamTCP {
		addr := netip.AddrPortFrom(bind, port)
		ln, err := listen(addr.String())
		if err != nil {
			return bindError("tcp", port, err)
		}
		f.resources[ln] = true
		if streamAddr(ln.Addr()) != addr {
			return bindError("tcp", port, errors.New("engine bound an unexpected address"))
		}
		starts = append(starts, func() { f.acceptTCP(ln, port) })
	}
	for _, port := range streamUDP {
		addr := netip.AddrPortFrom(bind, port)
		pc, err := packet(addr.String())
		if err != nil {
			return bindError("udp", port, err)
		}
		f.resources[pc] = true
		if streamAddr(pc.LocalAddr()) != addr {
			return bindError("udp", port, errors.New("engine bound an unexpected address"))
		}
		starts = append(starts, func() { f.serveUDP(pc, port) })
	}
	if acceptTrial != nil {
		// Older peers and installations without this optional port can still stream.
		addr := netip.AddrPortFrom(bind, desktopRoutePort()).String()
		if ln, err := listen(addr); err == nil {
			if streamAddr(ln.Addr()).String() == addr {
				f.resources[ln] = true
				starts = append(starts, func() { acceptTrial(f, ln) })
			} else {
				_ = ln.Close()
			}
		}
	}
	f.listeners = len(f.resources)
	for _, start := range starts {
		f.workers.Go(start)
	}
	go func() {
		<-ctx.Done()
		f.closeSockets()
		f.workers.Wait()
		close(f.done)
	}()
	return f, nil
}

func (f *streamForwarder) Close() {
	f.cancel()
	<-f.done
}

// Reserve an idle listener for a network change. Cancellation and registering an
// incoming connection share the same lock, so an established stream cannot be taken down.
func (f *streamForwarder) closeIfIdle() bool {
	f.mu.Lock()
	if f.ctx.Err() != nil || len(f.resources) != f.listeners || time.Since(f.lastPeerActivity) < 30*time.Second {
		f.mu.Unlock()
		return false
	}
	f.cancel()
	f.mu.Unlock()
	<-f.done
	return true
}

func (f *streamForwarder) closeSockets() {
	f.mu.Lock()
	owned := f.resources
	f.resources = make(map[io.Closer]bool)
	f.mu.Unlock()
	for c := range owned {
		_ = c.Close()
	}
}

func (f *streamForwarder) track(c net.Conn) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ctx.Err() != nil {
		_ = c.Close()
		return false
	}
	f.resources[c] = true
	f.lastPeerActivity = time.Now()
	return true
}

func (f *streamForwarder) release(c net.Conn) {
	_ = c.Close()
	f.mu.Lock()
	delete(f.resources, c)
	f.lastPeerActivity = time.Now()
	f.mu.Unlock()
}

func streamAddr(a net.Addr) netip.AddrPort {
	var endpoint netip.AddrPort
	switch v := a.(type) {
	case *net.TCPAddr:
		endpoint = v.AddrPort()
	case *net.UDPAddr:
		endpoint = v.AddrPort()
	default:
		if a != nil {
			endpoint, _ = netip.ParseAddrPort(a.String())
		}
	}
	return netip.AddrPortFrom(endpoint.Addr().Unmap(), endpoint.Port())
}

func (f *streamForwarder) connect(proto string, port uint16, alias netip.Addr) (net.Conn, bool) {
	ctx, cancel := context.WithTimeout(f.ctx, 4*time.Second)
	defer cancel()
	c, err := f.dial(ctx, proto, net.JoinHostPort(f.target.String(), strconv.Itoa(int(port))), alias)
	return c, err == nil && f.track(c)
}

func (f *streamForwarder) matches(ip, expected netip.Addr) bool {
	current, ok := f.sourceFor(ip)
	return ok && current == expected
}

func (f *streamForwarder) acceptTCP(ln net.Listener, port uint16) {
	for {
		in, err := ln.Accept()
		if err != nil {
			f.cancel()
			return
		}
		ip := streamAddr(in.RemoteAddr()).Addr().Unmap()
		alias, allowed := f.sourceFor(ip)
		if !ip.IsValid() || !allowed || f.directoryPending.Load() {
			_ = in.Close()
			continue
		}
		select {
		case f.tcpSlots <- struct{}{}:
		default:
			_ = in.Close()
			continue
		}
		if !f.track(in) {
			<-f.tcpSlots
			return
		}
		f.workers.Go(func() {
			defer func() { <-f.tcpSlots }()
			defer f.release(in)
			out, ok := f.connect("tcp", port, alias)
			if !ok {
				return
			}
			defer f.release(out)
			if f.matches(ip, alias) {
				f.pipeTCP(in, out, ip, alias)
			}
		})
	}
}

func (f *streamForwarder) pipeTCP(a, b net.Conn, ip, alias netip.Addr) {
	done := make(chan struct{}, 2)
	copyTo := func(dst, src net.Conn) {
		_, err := io.Copy(dst, src)
		if half, ok := dst.(interface{ CloseWrite() error }); err == nil && ok {
			_ = half.CloseWrite()
		} else {
			_ = dst.Close()
		}
		done <- struct{}{}
	}
	go copyTo(a, b)
	go copyTo(b, a)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for completed := 0; completed < 2; {
		select {
		case <-done:
			completed++
		case <-tick.C:
			if !f.matches(ip, alias) || f.ctx.Err() != nil {
				_ = a.Close()
				_ = b.Close()
			}
		}
	}
}

func (f *streamForwarder) serveUDP(pc net.PacketConn, port uint16) {
	// Each source UDP socket has a distinct connected target socket so media,
	// control and audio replies go back to their original ephemeral ports.
	var mu sync.Mutex
	type udpFlow struct {
		net.Conn
		alias netip.Addr
	}
	flows := make(map[netip.AddrPort]udpFlow)
	buf := make([]byte, 65535)
	for {
		count, sender, err := pc.ReadFrom(buf)
		if err != nil {
			f.cancel()
			return
		}
		source := streamAddr(sender)
		ip := source.Addr().Unmap()
		alias, allowed := f.sourceFor(ip)
		if !ip.IsValid() || !allowed {
			continue
		}
		mu.Lock()
		flow := flows[source]
		conn := flow.Conn
		full := len(flows) >= 8
		mu.Unlock()
		if conn != nil && flow.alias != alias {
			_ = conn.Close()
			continue
		}
		if conn == nil {
			if full || f.directoryPending.Load() {
				continue
			}
			var ok bool
			conn, ok = f.connect("udp", port, alias)
			if !ok {
				continue
			}
			mu.Lock()
			flows[source] = udpFlow{conn, alias}
			mu.Unlock()
			f.workers.Go(func() {
				defer f.release(conn)
				defer func() {
					mu.Lock()
					delete(flows, source)
					mu.Unlock()
				}()
				reply := make([]byte, 65535)
				hasVideo := false
				for {
					_ = conn.SetReadDeadline(time.Now().Add(udpIdle))
					n, err := conn.Read(reply)
					if err != nil || f.ctx.Err() != nil || !f.matches(ip, alias) {
						return
					}
					if _, err := pc.WriteTo(reply[:n], sender); err != nil {
						return
					}
					if f.videoPeers == nil && port == streamUDP[0] && n >= 32 {
						f.lastVideo.Store(time.Since(desktopStreamClock).Nanoseconds())
					}
					if !hasVideo && f.videoPeers != nil && port == streamUDP[0] && n >= 32 {
						f.markDesktopVideo(ip, 1)
						defer f.markDesktopVideo(ip, -1)
						hasVideo = true
					}
				}
			})
		}
		// A unidirectional active flow should not expire while it sends.
		_ = conn.SetReadDeadline(time.Now().Add(udpIdle))
		if _, err := conn.Write(buf[:count]); err != nil {
			_ = conn.Close()
		}
	}
}
