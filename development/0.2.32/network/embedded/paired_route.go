package main

import (
	"context"
	"io"
	"net"
	"net/netip"
	"time"
)

const desktopRouteDialTimeout = 800 * time.Millisecond

// Only the authenticated overlay can dial the optional listener. A route change
// is accepted only from this host's currently streaming, account-authorized peer.
type desktopPathNetwork interface {
	DialContext(context.Context, string, string) (net.Conn, error)
	IdentityForIP(netip.Addr) (string, string, bool)
	BeginDesktopPathTrial(ip netip.Addr, key string, fromDirect, acceptSelected bool) (func(bool) bool, bool)
}

func routeByte(c net.Conn, expected byte) bool {
	var value [1]byte
	_, err := io.ReadFull(c, value[:])
	return err == nil && value[0] == expected
}
func writeRouteByte(c net.Conn, b byte) bool {
	n, err := c.Write([]byte{b})
	return n == 1 && err == nil
}

func beginPairedPathTrial(ctx context.Context, n desktopPathNetwork, peer binding, fromDirect bool, dialTimeout time.Duration) (func(bool) bool, bool) {
	dial, stopDial := context.WithTimeout(ctx, dialTimeout)
	c, err := n.DialContext(dial, "tcp", netip.AddrPortFrom(peer.ip, desktopRoutePort()).String())
	stopDial()
	if err != nil {
		return nil, false
	}
	deadline, _ := ctx.Deadline()
	if deadline.IsZero() {
		deadline = time.Now().Add(5 * time.Second)
	}
	_ = c.SetDeadline(deadline)
	stop := context.AfterFunc(ctx, func() { _ = c.SetDeadline(time.Now()) })
	closeTrial := func() { stop(); _ = c.Close() }
	request := []byte{'D', 'D', 'R', '1', 0}
	if fromDirect {
		request[4] = 1
	}
	if written, err := c.Write(request); err != nil || written != len(request) || !routeByte(c, 'Y') {
		closeTrial()
		return nil, false
	}
	local, ok := n.BeginDesktopPathTrial(peer.ip, peer.key, fromDirect, false)
	if !ok {
		writeRouteByte(c, 'R')
		closeTrial()
		return nil, false
	}
	// Late packets from the original route can arrive just after switching.
	// Wait for the trial endpoint to settle before collecting its three samples.
	select {
	case <-ctx.Done():
		local(false)
		closeTrial()
		return nil, false
	case <-time.After(260 * time.Millisecond):
	}
	return func(keep bool) bool {
		defer closeTrial()
		if !keep {
			remote := writeRouteByte(c, 'R') && routeByte(c, 'Y')
			return local(false) && remote
		}
		if !writeRouteByte(c, 'P') || !routeByte(c, 'Y') || !writeRouteByte(c, 'K') || !routeByte(c, 'Y') {
			local(false)
			return false
		}
		return local(true)
	}, true
}

// A new flow has no pending retransmission from the broken link. Its only
// destination is the current paired device's route listener on the overlay.
type desktopDialer interface {
	DialContext(context.Context, string, string) (net.Conn, error)
}

func desktopPeerAnswers(ctx context.Context, n desktopDialer, peer binding) bool {
	probe, cancel := context.WithTimeout(ctx, 380*time.Millisecond)
	defer cancel()
	c, err := n.DialContext(probe, "tcp", netip.AddrPortFrom(peer.ip, desktopRoutePort()).String())
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// Leave healthy video entirely on its chosen route. If video goes quiet,
// distinguish an idle screen from a failed path using two independent probes.
