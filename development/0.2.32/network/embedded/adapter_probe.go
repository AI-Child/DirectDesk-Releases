package main

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"time"

	"github.com/netbirdio/netbird/client/internal/peer"
)

type desktopAdapterNetwork interface {
	DesktopAdapterPath(netip.Addr, string, string) *peer.DesktopAdapterPath
	DialContext(context.Context, string, string) (net.Conn, error)
}

// Use the existing authorized overlay to agree on single-use tokens. The
// replies themselves must traverse the connected alternate-interface socket.
func (f *streamForwarder) answerAdapterProbe(c net.Conn, paths desktopPathNetwork, ip netip.Addr, key string, authorized func() bool, kind string, releaseSlot func()) {
	n, ok := paths.(desktopAdapterNetwork)
	if !ok {
		writeRouteByte(c, 'N')
		return
	}
	path := n.DesktopAdapterPath(ip, key, "")
	if path == nil || !writeRouteByte(c, 'A') {
		return
	}
	valid := func() bool { return authorized() && path.Valid() }
	var sender netip.AddrPort
	for range routeSamples {
		var tokens [32]byte
		if _, err := io.ReadFull(c, tokens[:]); err != nil || !valid() {
			return
		}
		ctx, cancel := context.WithTimeout(f.ctx, 1200*time.Millisecond)
		from, answered := path.Answer(ctx, [16]byte(tokens[:16]), [16]byte(tokens[16:]), sender, func() bool { return writeRouteByte(c, 'Y') }, valid)
		cancel()
		if !answered {
			return
		}
		sender = from
	}
	if !valid() || !writeRouteByte(c, 'K') {
		return
	}
	if kind == "DDI3" {
		writeAdapterSource(c, sender)
		return
	}
	if kind != "DDI2" {
		return
	}
	var action [1]byte
	if _, err := io.ReadFull(c, action[:]); err != nil || (action[0] != 'S' && action[0] != 'W') || !valid() {
		return
	}
	// Agree on one authenticated return signal before moving the data. It
	// can reach this host over the original NIC even if the new path dies.
	var rollback [32]byte
	if _, err := io.ReadFull(c, rollback[:]); err != nil || !valid() {
		return
	}
	restore, forget := path.Base([16]byte(rollback[16:]), [16]byte(rollback[:16]), valid)
	if forget == nil {
		return
	}
	defer forget()
	var activate func() bool
	var release func()
	warm := action[0] == 'W'
	wake := make(chan struct{}, 1)
	var promoted chan struct{}
	if warm {
		if path.Watch == nil || !path.Direct() {
			return
		}
		activate, release = path.Watch(sender, wake)
		promoted = make(chan struct{})
	} else {
		activate, release = path.Arm(sender, nil)
	}
	if release == nil {
		return
	}
	defer release()
	if !writeRouteByte(c, 'Y') || !routeByte(c, 'C') || !valid() || (!warm && !activate()) || !writeRouteByte(c, 'Y') {
		return
	}
	if warm && !writeAdapterSource(c, sender) {
		return
	}
	// The persistent lease is already limited to one per authenticated peer.
	// Free the short-lived negotiation slot for other simultaneous desktops.
	releaseSlot()
	lease, cancel := context.WithCancel(f.ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if restore(lease, false) && valid() {
			release()
			_ = c.Close()
		}
	}()
	var watchDone chan struct{}
	if warm {
		watchDone = make(chan struct{})
		go func() {
			defer close(watchDone)
			select {
			case <-lease.Done():
				return
			case <-wake:
				// WireGuard authenticated a packet from the same endpoint that
				// answered all three challenges on this paired desktop.
				if !valid() || !path.Direct() || !activate() {
					_ = c.Close()
					return
				}
				close(promoted)
				_ = c.SetReadDeadline(time.Now().Add(4 * time.Second))
			}
		}()
	}
	f.serveAdapterLease(c, path, valid, promoted)
	cancel()
	<-done
	if watchDone != nil {
		<-watchDone
	}
}

func sampleDesktopAdapter(ctx context.Context, n desktopAdapterNetwork, peer binding, path *peer.DesktopAdapterPath, udp net.Conn, valid func() bool, maySwitch bool, sameSource ...netip.AddrPort) (samples, base []int, lease net.Conn) {
	if ctx.Err() != nil || !valid() || !path.Valid() {
		return nil, nil, nil
	}
	remote := netip.AddrPortFrom(peer.ip, desktopRoutePort())
	dial, cancel := context.WithTimeout(ctx, 800*time.Millisecond)
	control, err := n.DialContext(dial, "tcp", remote.String())
	cancel()
	if err != nil {
		return nil, nil, nil
	}
	defer func() {
		if lease == nil {
			_ = control.Close()
		}
	}()
	deadline, _ := ctx.Deadline()
	if deadline.IsZero() {
		deadline = time.Now().Add(3 * time.Second)
	}
	_ = control.SetDeadline(deadline)
	interrupted := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		_ = control.Close()
		_ = udp.SetReadDeadline(time.Now())
		close(interrupted)
	})
	defer func() {
		if !stop() {
			<-interrupted
		}
	}()
	request := [5]byte{'D', 'D', 'I', '1', routeSamples}
	if len(sameSource) > 0 {
		request[3] = '3'
	} else if maySwitch {
		request[3] = '2'
	}
	if written, err := control.Write(request[:]); err != nil || written != len(request) {
		return nil, nil, nil
	}
	var response [1]byte
	if _, err := io.ReadFull(control, response[:]); err != nil {
		// The first-generation host closes an unknown version before sending
		// an acknowledgement. Keep its measured recovery hint without attempting
		// a live handoff or treating a lost challenge as an older protocol.
		if maySwitch && errors.Is(err, io.EOF) && ctx.Err() == nil && valid() {
			_ = control.Close()
			return sampleDesktopAdapter(ctx, n, peer, path, udp, valid, false)
		}
		return nil, nil, nil
	}
	if response[0] != 'A' {
		return nil, nil, nil
	}
	samples = make([]int, 0, routeSamples)
	base = make([]int, 0, routeSamples)
	for range routeSamples {
		if ctx.Err() != nil || !valid() || !path.Valid() {
			return nil, nil, nil
		}
		var tokens [32]byte
		rand.Read(tokens[:])
		currentStart := time.Now()
		if w, err := control.Write(tokens[:]); err != nil || w != len(tokens) || !routeByte(control, 'Y') {
			return nil, nil, nil
		}
		base = append(base, roundTripMillis(time.Since(currentStart)))
		var question, want [20]byte
		copy(question[:4], "DDI1")
		copy(want[:4], "DDI1")
		copy(question[4:], tokens[:16])
		copy(want[4:], tokens[16:])
		start := time.Now()
		until := start.Add(850 * time.Millisecond)
		if deadline.Before(until) {
			until = deadline
		}
		_ = udp.SetDeadline(until)
		if w, err := udp.Write(question[:]); err != nil || w != len(question) {
			return nil, nil, nil
		}
		// A duplicate from a previous sample or an oversized packet must not
		// satisfy this sample, even if its prefix happens to match.
		var got [21]byte
		for {
			r, err := udp.Read(got[:])
			if err != nil || ctx.Err() != nil {
				return nil, nil, nil
			}
			if r == len(want) && [20]byte(got[:20]) == want {
				break
			}
		}
		samples = append(samples, roundTripMillis(time.Since(start)))
	}
	if !routeByte(control, 'K') || ctx.Err() != nil || !valid() || !path.Valid() {
		return nil, nil, nil
	}
	if len(sameSource) > 0 && readAdapterSource(control) != sameSource[0] {
		return nil, nil, nil
	}
	if maySwitch {
		return samples, base, control
	}
	return samples, base, nil
}

func writeAdapterSource(c net.Conn, ap netip.AddrPort) bool {
	if !ap.Addr().Is4() || ap.Port() == 0 {
		return false
	}
	var wire [6]byte
	ip := ap.Addr().As4()
	copy(wire[:4], ip[:])
	binary.BigEndian.PutUint16(wire[4:], ap.Port())
	n, err := c.Write(wire[:])
	return err == nil && n == len(wire)
}
func readAdapterSource(c net.Conn) netip.AddrPort {
	var wire [6]byte
	if _, err := io.ReadFull(c, wire[:]); err != nil {
		return netip.AddrPort{}
	}
	return netip.AddrPortFrom(netip.AddrFrom4([4]byte(wire[:4])), binary.BigEndian.Uint16(wire[4:]))
}
