package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"net/netip"
	"time"

	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
)

// Both probes travel inside the authenticated network to the same directory peer.
// ICMP works with desktop sharing off. The discovery handshake covers peers that filter ICMP.
func peerRTT(parent context.Context, network streamNetwork, ip netip.Addr) int {
	if parent.Err() != nil || !streamOverlayIP(ip) {
		return 0
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	results := make(chan int, 2)
	go func() { results <- echoRTT(ctx, network, ip) }()
	// A TCP probe reaches the desktop listener and looks like a recent session.
	// Leave it idle on a responsive ICMP path so two standby peers can still
	// compare their network adapters. Retain TCP for networks filtering ICMP.
	headStart := 25 * time.Millisecond
	if deadline, ok := ctx.Deadline(); ok {
		headStart = min(headStart, time.Until(deadline)/4)
	}
	timer := time.NewTimer(headStart)
	defer timer.Stop()
	pending := 2
	select {
	case <-ctx.Done():
		return 0
	case ms := <-results:
		if ms > 0 && parent.Err() == nil {
			return ms
		}
		pending--
	case <-timer.C:
	}
	go func() {
		start := time.Now()
		c, err := network.DialContext(ctx, "tcp", netip.AddrPortFrom(ip, 47989).String())
		if err != nil {
			results <- 0
			return
		}
		rtt := roundTripMillis(time.Since(start))
		_ = c.Close()
		results <- rtt
	}()
	first := 0
	for range pending {
		if ms := <-results; ms > 0 && first == 0 && parent.Err() == nil {
			first = ms
			cancel()
		}
	}
	return first
}

func echoRTT(ctx context.Context, network streamNetwork, ip netip.Addr) int {
	deadline, ok := ctx.Deadline()
	if !ok || ctx.Err() != nil {
		return 0
	}
	c, err := network.DialContext(ctx, "ping4", ip.String())
	if err != nil {
		return 0
	}
	defer c.Close()
	if err := c.SetReadDeadline(deadline); err != nil {
		return 0
	}
	stop := context.AfterFunc(ctx, func() { _ = c.SetReadDeadline(time.Now()) })
	defer stop()
	var challenge [16]byte
	rand.Read(challenge[:])
	const seq = 1
	packet, err := (&icmp.Message{Type: ipv4.ICMPTypeEcho, Body: &icmp.Echo{Seq: seq, Data: challenge[:]}}).Marshal(nil)
	if err != nil || ctx.Err() != nil {
		return 0
	}
	start := time.Now()
	if n, err := c.Write(packet); err != nil || n != len(packet) {
		return 0
	}
	var buf [64]byte
	n, err := c.Read(buf[:])
	if err != nil || ctx.Err() != nil {
		return 0
	}
	reply, err := icmp.ParseMessage(1, buf[:n])
	if err != nil || reply.Type != ipv4.ICMPTypeEchoReply || reply.Code != 0 {
		return 0
	}
	echo, ok := reply.Body.(*icmp.Echo)
	if !ok || echo.Seq != seq || !bytes.Equal(echo.Data, challenge[:]) {
		return 0
	}
	return roundTripMillis(time.Since(start))
}
