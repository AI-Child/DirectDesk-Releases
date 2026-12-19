package main

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sync/atomic"
	"time"
)

var errDesktopPeerChanged = errors.New("desktop peer authorization changed")

const desktopReplyTimeout = 3 * time.Second

// The route probe already opened this socket. Reuse it for one discovery
// request so a healthy Windows path needs only one TCP handshake.
func checkConnectedDesktop(ctx context.Context, connection net.Conn, endpoint netip.AddrPort) error {
	defer connection.Close()
	var used atomic.Bool
	dial := func(ctx context.Context, network, address string) (net.Conn, error) {
		if network != "tcp" || address != endpoint.String() || ctx.Err() != nil || used.Swap(true) {
			return nil, errors.New("unexpected desktop discovery dial")
		}
		return connection, nil
	}
	return readDesktopReady(ctx, dial, endpoint)
}

// A selected route can still reach a listener whose desktop service is
// starting. Wait on that peer without restarting or changing user networking.
func waitDesktopService(ctx context.Context, network desktopDialer, endpoint netip.AddrPort, authorized func() bool) error {
	check := func() error {
		if !authorized() {
			return errDesktopPeerChanged
		}
		probe, stop := context.WithTimeout(ctx, desktopReplyTimeout)
		defer stop()
		err := readDesktopReady(probe, network.DialContext, endpoint)
		if !authorized() {
			return errDesktopPeerChanged
		}
		return err
	}
	if err := check(); err == nil || errors.Is(err, errDesktopPeerChanged) {
		return err
	}
	select {
	case <-time.After(200 * time.Millisecond):
		return check()
	case <-ctx.Done():
		return ctx.Err()
	}
}
