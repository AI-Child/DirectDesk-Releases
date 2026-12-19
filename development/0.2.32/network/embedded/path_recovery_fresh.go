package main

import (
	"context"
	"crypto/subtle"
	"io"
	"net"
	"net/netip"
	"sync"
	"time"
)

const freshRecoveryTimeout = 4 * time.Second

// The receipt is issued on the existing authenticated stream and never goes
// into the standby probe packets. Only one fresh control socket can claim it.
type desktopPathReservation struct {
	peer       binding
	fromDirect bool
	ticket     [32]byte
	commit     chan net.Conn
	done       chan struct{}
}

func (f *streamForwarder) answerFreshPathReservation(c net.Conn, paths desktopPathNetwork, peer binding, fromDirect bool, authorized func() bool, releaseSlot func()) {
	n, ok := paths.(desktopRecoveryNetwork)
	if !ok {
		return
	}
	valid := recoveryAuthorization(n, peer, func() bool { return f.ctx.Err() == nil && authorized() })
	if !valid() || !n.DesktopPathMatches(peer.ip, peer.key, fromDirect) {
		writeRouteByte(c, 'N')
		return
	}
	if !writeRouteByte(c, 'V') {
		return
	}
	reservation := &desktopPathReservation{peer: peer, fromDirect: fromDirect, commit: make(chan net.Conn), done: make(chan struct{})}
	var tokens recoveryTokens
	for i := range tokens {
		if _, err := io.ReadFull(c, tokens[i][:]); err != nil {
			return
		}
	}
	if _, err := io.ReadFull(c, reservation.ticket[:]); err != nil || reservation.ticket == ([32]byte{}) || !valid() {
		return
	}
	release, ok := f.holdPathReservation(peer.ip, reservation)
	if !ok {
		writeRouteByte(c, 'N')
		return
	}
	defer release()
	defer close(reservation.done)
	pings, unregister := registerRecovery(n, peer, fromDirect, tokens, false, valid)
	if unregister == nil {
		writeRouteByte(c, 'N')
		return
	}
	defer unregister()
	if !writeRouteByte(c, 'A') {
		return
	}
	releaseSlot()
	watch, cancel := context.WithCancel(f.ctx)
	var workers sync.WaitGroup
	defer func() { cancel(); _ = c.Close(); workers.Wait() }()
	proof := make(chan struct{}, len(pings))
	for _, ping := range pings {
		workers.Go(func() {
			if ping(watch, false) {
				proof <- struct{}{}
			}
		})
	}
	heartbeatsDone := make(chan struct{})
	workers.Go(func() {
		defer close(heartbeatsDone)
		for valid() && watch.Err() == nil {
			_ = c.SetDeadline(time.Now().Add(recoveryIdle))
			if !routeByte(c, 'H') || !valid() || !writeRouteByte(c, 'I') {
				return
			}
		}
	})
	select {
	case <-watch.Done():
		return
	case <-heartbeatsDone:
		// A reset of the old stream can race the final standby probe.
		timer := time.NewTimer(recoveryReply)
		defer timer.Stop()
		select {
		case <-watch.Done():
			return
		case <-timer.C:
			return
		case <-proof:
		}
	case <-proof:
	}
	if !valid() {
		return
	}
	// The reserved probe may temporarily select the standby path. A separate
	// authenticated control socket must confirm it before the trial is kept.
	finish, ok := n.BeginDesktopPathTrial(peer.ip, peer.key, fromDirect, true)
	if !ok {
		return
	}
	committed := false
	defer func() {
		if !committed {
			finish(false)
		}
	}()
	trial, stop := context.WithTimeout(watch, freshRecoveryTimeout)
	defer stop()
	select {
	case <-trial.Done():
	case control := <-reservation.commit:
		deadline, _ := trial.Deadline()
		_ = control.SetDeadline(deadline)
		if valid() && writeRouteByte(control, 'T') && routeByte(control, 'K') && valid() && trial.Err() == nil {
			committed = finish(true)
			if committed {
				writeRouteByte(control, 'D')
			}
		}
	}
}

func (f *streamForwarder) answerFreshPathCommit(c net.Conn, peer binding, fromDirect bool) {
	var ticket [32]byte
	if _, err := io.ReadFull(c, ticket[:]); err != nil {
		return
	}
	f.mu.Lock()
	reservation := f.pathReservations[peer.ip]
	f.mu.Unlock()
	if reservation == nil || reservation.commit == nil || reservation.peer != peer || reservation.fromDirect != fromDirect ||
		subtle.ConstantTimeCompare(ticket[:], reservation.ticket[:]) != 1 {
		return
	}
	wait := time.NewTimer(freshRecoveryTimeout)
	defer wait.Stop()
	select {
	case <-f.ctx.Done():
	case <-reservation.done:
	case <-wait.C:
	case reservation.commit <- c:
		<-reservation.done
	}
}

func promoteFreshPath(ctx context.Context, n desktopRecoveryNetwork, peer binding, fromDirect bool, ticket [32]byte, valid func() bool) bool {
	finish, ok := n.BeginDesktopPathTrial(peer.ip, peer.key, fromDirect, false)
	if !ok {
		return false
	}
	committed := false
	defer func() {
		if !committed {
			finish(false)
		}
	}()
	trial, cancel := context.WithTimeout(ctx, freshRecoveryTimeout)
	defer cancel()
	c, err := n.DialContext(trial, "tcp", netip.AddrPortFrom(peer.ip, desktopRoutePort()).String())
	if err != nil {
		return false
	}
	defer c.Close()
	stop := context.AfterFunc(trial, func() { _ = c.Close() })
	defer stop()
	deadline, _ := trial.Deadline()
	_ = c.SetDeadline(deadline)
	request := [37]byte{'D', 'D', 'F', '3', 0}
	if fromDirect {
		request[4] = 1
	}
	copy(request[5:], ticket[:])
	if !valid() {
		return false
	}
	if written, err := c.Write(request[:]); err != nil || written != len(request) || !routeByte(c, 'T') ||
		!valid() || !writeRouteByte(c, 'K') || !routeByte(c, 'D') || trial.Err() != nil || !valid() {
		return false
	}
	committed = finish(true)
	return committed
}
