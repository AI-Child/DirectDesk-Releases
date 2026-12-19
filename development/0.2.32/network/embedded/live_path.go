package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"sync"
	"time"
)

// sourceFor must return a unique alias for a currently account-authorized peer.
// Unknown devices, duplicate aliases and expired directory snapshots must deny.
func startStreamHost(ctx context.Context, n streamNetwork, localOverlay netip.Addr, notify func(netip.Addr), sourceFor func(netip.Addr) (netip.Addr, bool)) (*streamForwarder, error) {
	if n == nil || !streamOverlayIP(localOverlay) || sourceFor == nil {
		return nil, errors.New("invalid local overlay address or device authorization")
	}
	checked := func(ip netip.Addr) (netip.Addr, bool) {
		alias, ok := sourceFor(ip)
		return alias, ok && pairingRange.Contains(alias)
	}
	sunshine := netip.MustParseAddr("127.0.0.1")
	videoTarget := netip.AddrPortFrom(sunshine, streamUDP[0]).String()
	dial := func(ctx context.Context, proto, addr string, alias netip.Addr) (net.Conn, error) {
		local := netip.AddrPortFrom(alias, 0)
		d := net.Dialer{}
		if proto == "tcp" {
			d.LocalAddr = net.TCPAddrFromAddrPort(local)
		} else {
			d.LocalAddr = net.UDPAddrFromAddrPort(local)
		}
		c, err := d.DialContext(ctx, proto+"4", addr)
		if err == nil && proto == "udp" && addr == videoTarget {
			// Sunshine can emit a whole 4K frame in one burst. Windows' default
			// 64 KiB receive queue discarded packets before they reached WireGuard.
			// Keep the OS default if it cannot allocate the larger per-flow queue.
			_ = c.(*net.UDPConn).SetReadBuffer(videoReceiveBuffer)
		}
		return c, err
	}
	var acceptTrial func(*streamForwarder, net.Listener)
	if paths, ok := n.(desktopPathNetwork); ok {
		acceptTrial = func(f *streamForwarder, ln net.Listener) { f.acceptPathTrials(ln, paths) }
	}
	return startStream(ctx, localOverlay, sunshine, notify, checked, n.ListenTCP, n.ListenUDP, dial, acceptTrial)
}

func (f *streamForwarder) hasVideoFrom(ip netip.Addr) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ctx.Err() == nil && f.videoPeers[ip] > 0
}

func (f *streamForwarder) acceptPathTrials(ln net.Listener, paths desktopPathNetwork) {
	slots := make(chan struct{}, 4)
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		ip := streamAddr(c.RemoteAddr()).Addr().Unmap()
		alias, authorized := f.sourceFor(ip)
		if !authorized || !f.hasVideoFrom(ip) {
			c.Close()
			continue
		}
		select {
		case slots <- struct{}{}:
		default:
			c.Close()
			continue
		}
		if !f.track(c) {
			<-slots
			return
		}
		f.workers.Go(func() {
			releaseSlot := sync.OnceFunc(func() { <-slots })
			defer releaseSlot()
			defer f.release(c)
			f.answerPathTrial(c, paths, ip, alias, releaseSlot)
		})
	}
}
func (f *streamForwarder) answerPathTrial(c net.Conn, paths desktopPathNetwork, ip, alias netip.Addr, releaseSlot func()) {
	_ = c.SetDeadline(time.Now().Add(6 * time.Second))
	authorized := func() bool { return f.hasVideoFrom(ip) && f.matches(ip, alias) }
	var request [5]byte
	if _, err := io.ReadFull(c, request[:]); err != nil || !authorized() {
		return
	}
	key, _, ok := paths.IdentityForIP(ip)
	if !ok || pairingAddress(key) != alias {
		return
	}
	kind := string(request[:4])
	if kind == "DDF1" && request[4] <= 1 {
		f.answerPathReservation(c, paths, binding{ip: ip, key: key, alias: alias}, request[4] == 1, authorized, releaseSlot)
		return
	}
	if kind == "DDF2" && request[4] <= 1 {
		f.answerFreshPathReservation(c, paths, binding{ip: ip, key: key, alias: alias}, request[4] == 1, authorized, releaseSlot)
		return
	}
	if kind == "DDF3" && request[4] <= 1 {
		f.answerFreshPathCommit(c, binding{ip: ip, key: key, alias: alias}, request[4] == 1)
		return
	}
	if (kind == "DDI1" || kind == "DDI2" || kind == "DDI3") && request[4] == routeSamples {
		f.answerAdapterProbe(c, paths, ip, key, authorized, kind, releaseSlot)
		return
	}
	if (kind == "DDP1" || kind == "DDP2") && request[4] == routeSamples {
		f.answerStandbyProbe(c, paths, ip, key, kind == "DDP1", authorized)
		return
	}
	if string(request[:4]) != "DDR1" || request[4] > 1 {
		return
	}
	finish, ok := paths.BeginDesktopPathTrial(ip, key, request[4] == 1, true)
	if !ok {
		return
	}
	settled := false
	defer func() {
		if !settled {
			finish(false)
		}
	}()
	if !writeRouteByte(c, 'Y') {
		return
	}
	var command [1]byte
	if _, err := io.ReadFull(c, command[:]); err != nil {
		return
	}
	if command[0] == 'R' {
		settled = true
		if finish(false) {
			writeRouteByte(c, 'Y')
		}
		return
	}
	// Keep the original path available until the controller has measured the
	// trial and has explicitly acknowledged the host's readiness to commit.
	if command[0] != 'P' || !authorized() || !writeRouteByte(c, 'Y') || !routeByte(c, 'K') || !authorized() {
		return
	}
	settled = true
	if finish(true) {
		writeRouteByte(c, 'Y')
	}
}
