package main

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"net/netip"
	"time"
)

// Each sample uses either the peer's negotiated direct socket or its live relay
// connection. Neither side accepts a caller-supplied remote endpoint.
type desktopProbeNetwork interface {
	PrepareDesktopStandbyProbe(netip.Addr, string, bool, [16]byte, [16]byte, func() bool) (func(context.Context, bool) bool, func())
}

func (f *streamForwarder) answerStandbyProbe(c net.Conn, paths desktopPathNetwork, ip netip.Addr, key string, direct bool, authorized func() bool) {
	n, ok := paths.(desktopProbeNetwork)
	if !ok {
		writeRouteByte(c, 'N')
		return
	}
	// The caller has already been authenticated and is actively receiving video.
	// Only this bounded standby measurement gets the longer deadline.
	_ = c.SetDeadline(time.Now().Add(14 * time.Second))
	if !writeRouteByte(c, 'P') {
		return
	}
	for range routeSamples {
		var tokens [32]byte
		if _, err := io.ReadFull(c, tokens[:]); err != nil || !authorized() {
			return
		}
		exchange, release := n.PrepareDesktopStandbyProbe(ip, key, direct, [16]byte(tokens[16:]), [16]byte(tokens[:16]), authorized)
		if exchange == nil {
			writeRouteByte(c, 'N')
			return
		}
		ctx, cancel := context.WithTimeout(f.ctx, 3500*time.Millisecond)
		ok := writeRouteByte(c, 'Y') && authorized() && exchange(ctx, false)
		cancel()
		release()
		if !ok {
			return
		}
	}
}

// Only a peer closing the version request, as older clients do, opts into the
// previous in-stream trial. With a negotiated probe, missing replies keep media
// on its current path. No discovery ports are opened on the physical network.
func measureStandbyPath(ctx context.Context, network desktopPathNetwork, peer binding, direct bool, sampleTimeout, dialTimeout time.Duration, authorized func() bool) ([]int, bool) {
	n, ok := network.(desktopProbeNetwork)
	if !ok {
		return nil, false
	}
	if !authorized() || ctx.Err() != nil {
		return nil, true
	}
	dial, cancel := context.WithTimeout(ctx, dialTimeout)
	c, err := network.DialContext(dial, "tcp", netip.AddrPortFrom(peer.ip, desktopRoutePort()).String())
	cancel()
	if err != nil {
		return nil, true
	}
	defer c.Close()
	deadline, hasDeadline := ctx.Deadline()
	if !hasDeadline {
		deadline = time.Now().Add(4 * time.Second)
	}
	_ = c.SetDeadline(deadline)
	stop := context.AfterFunc(ctx, func() { _ = c.SetDeadline(time.Now()) })
	defer stop()
	request := [5]byte{'D', 'D', 'P', '1', routeSamples}
	if !direct {
		request[3] = '2'
	}
	if written, err := c.Write(request[:]); err != nil || written != len(request) {
		return nil, true
	}
	var version [1]byte
	if _, err := io.ReadFull(c, version[:]); err != nil {
		return nil, !(errors.Is(err, io.EOF) && ctx.Err() == nil && authorized())
	}
	if version[0] != 'P' {
		return nil, true
	}
	samples := make([]int, 0, routeSamples)
	for range routeSamples {
		if !authorized() || ctx.Err() != nil {
			return samples, true
		}
		ms := sampleStandbyPath(ctx, n, c, peer, direct, sampleTimeout, authorized)
		if ms <= 0 {
			return samples, true
		}
		samples = append(samples, ms)
	}
	return samples, true
}

func sampleStandbyPath(ctx context.Context, network desktopProbeNetwork, c net.Conn, peer binding, direct bool, timeout time.Duration, authorized func() bool) int {
	var tokens [32]byte
	rand.Read(tokens[:])
	exchange, release := network.PrepareDesktopStandbyProbe(peer.ip, peer.key, direct, [16]byte(tokens[:16]), [16]byte(tokens[16:]), authorized)
	if exchange == nil {
		return 0
	}
	defer release()
	if written, err := c.Write(tokens[:]); err != nil || written != len(tokens) || !routeByte(c, 'Y') {
		return 0
	}
	probe, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	start := time.Now()
	if !exchange(probe, true) {
		return 0
	}
	return roundTripMillis(time.Since(start))
}
