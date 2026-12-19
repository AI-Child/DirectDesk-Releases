package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"io"
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"
)

type recoveryTestPeer struct {
	*trialPipe
	proof         chan struct{}
	registrations atomic.Int32
}

type recoveryTestDialer func(context.Context) (net.Conn, error)

func (dial recoveryTestDialer) DialContext(ctx context.Context, _, _ string) (net.Conn, error) {
	return dial(ctx)
}

func TestDesktopFailoverOverlapsIndependentConnectivityChecks(t *testing.T) {
	peer := binding{ip: netip.MustParseAddr("192.0.2.41"), key: "paired"}
	for _, secondAnswers := range []bool{false, true} {
		ctx, cancel := context.WithCancel(t.Context())
		var attempts, inFlight atomic.Int32
		secondStarted := make(chan int32, 1)
		finish := make(chan struct{})
		dial := recoveryTestDialer(func(ctx context.Context) (net.Conn, error) {
			first := attempts.Add(1) == 1
			concurrent := inFlight.Add(1)
			defer inFlight.Add(-1)
			if !first {
				secondStarted <- concurrent
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-finish:
			}
			if first || !secondAnswers {
				return nil, io.ErrUnexpectedEOF
			}
			local, remote := net.Pipe()
			remote.Close()
			return local, nil
		})
		result := make(chan bool, 1)
		go func() { result <- desktopPrimaryUnreachable(ctx, dial, peer) }()
		select {
		case concurrent := <-secondStarted:
			if concurrent != 2 {
				cancel()
				t.Fatal("The connectivity checks ran in sequence")
			}
		case <-time.After(2 * time.Second):
			cancel()
			t.Fatal("The second connectivity check did not start before the first finished")
		}
		close(finish)
		if lost := <-result; lost == secondAnswers {
			cancel()
			t.Fatalf("reachable on second check: %v, route marked lost: %v", secondAnswers, lost)
		}
		cancel()
	}
}

func TestDesktopFailoverDistinguishesLegacyHostFromFreshReservationClosing(t *testing.T) {
	peer := binding{ip: netip.MustParseAddr("192.0.2.43"), key: "paired"}
	for _, recognizesFresh := range []bool{false, true} {
		done := make(chan struct{})
		dial := recoveryTestDialer(func(context.Context) (net.Conn, error) {
			local, remote := net.Pipe()
			go func() {
				defer close(done)
				defer remote.Close()
				_ = remote.SetDeadline(time.Now().Add(time.Second))
				var header [5]byte
				if _, err := io.ReadFull(remote, header[:]); err == nil && recognizesFresh && writeRouteByte(remote, 'V') {
					var reservation [96]byte
					_, _ = io.ReadFull(remote, reservation[:])
				}
			}()
			return local, nil
		})
		var ticket [32]byte
		ticket[0] = 1
		_, err := reservePathControl(t.Context(), dial, peer, true, recoveryTokens{}, ticket[:])
		<-done
		want := errFreshRecoveryUnsupported
		if recognizesFresh {
			want = errRouteUnavailable
		}
		if err != want {
			t.Fatalf("fresh support acknowledged: %v, refusal: %v, want %v", recognizesFresh, err, want)
		}
	}
}

func (n *recoveryTestPeer) DesktopPathMatches(ip netip.Addr, key string, direct bool) bool {
	return n.peer.ip == ip && n.peer.key == key && n.direct.Load() == direct
}
func (n *recoveryTestPeer) PrepareDesktopStandbyProbe(ip netip.Addr, key string, direct bool, tx, rx [16]byte, valid func() bool) (func(context.Context, bool) bool, func()) {
	if n.peer.ip != ip || n.peer.key != key || n.direct.Load() == direct || tx == rx {
		return nil, nil
	}
	n.registrations.Add(1)
	return func(ctx context.Context, _ bool) bool {
		select {
		case <-ctx.Done():
			return false
		case <-n.proof:
			return valid()
		}
	}, func() { n.registrations.Add(-1) }
}

func TestDesktopFailoverRequiresActivePairAndFreshProof(t *testing.T) {
	b := binding{ip: netip.MustParseAddr("192.0.2.28"), key: "test-paired-key"}
	for _, scenario := range []string{"commit", "unproven alternate", "revoked", "disconnect during trial", "idle close"} {
		t.Run(scenario, func(t *testing.T) {
			h := &recoveryTestPeer{trialPipe: &trialPipe{peer: b}, proof: make(chan struct{})}
			h.direct.Store(true)
			var authorized atomic.Bool
			authorized.Store(true)
			f := &streamForwarder{ctx: t.Context()}
			a, c := net.Pipe()
			defer a.Close()
			_ = a.SetDeadline(time.Now().Add(3 * time.Second))
			done := make(chan struct{})
			go func() {
				defer close(done)
				defer c.Close()
				f.answerPathReservation(c, h, b, true, authorized.Load, func() {})
			}()
			var tokens [64]byte
			rand.Read(tokens[:])
			if _, err := a.Write(tokens[:]); err != nil || !routeByte(a, 'A') {
				t.Fatal("no standby registration")
			}
			if _, allowed := f.holdPathReservation(b.ip, &desktopPathReservation{}); allowed {
				t.Fatal("duplicate host registration")
			}
			// A pending heartbeat may arrive after the tunnel has roamed.
			h.direct.Store(false)
			if !writeRouteByte(a, 'H') || !routeByte(a, 'I') {
				t.Fatal("delayed keepalive failed on the authenticated channel")
			}
			h.direct.Store(true)
			if !writeRouteByte(a, 'H') || !routeByte(a, 'I') {
				t.Fatal("healthy keepalive failed")
			}
			if !h.direct.Load() {
				t.Fatal("healthy standby changed the route")
			}
			if scenario == "idle close" {
				a.Close()
			} else {
				if scenario != "unproven alternate" {
					close(h.proof)
				}
				if scenario == "revoked" {
					authorized.Store(false)
				}
				// Revocation may close the connection before the client writes.
				if !writeRouteByte(a, 'S') && scenario != "revoked" {
					t.Fatal("unable to request trial")
				}
				if scenario == "commit" || scenario == "disconnect during trial" {
					if !routeByte(a, 'T') {
						t.Fatal("authenticated proved trial failed")
					}
					if scenario == "commit" {
						if !writeRouteByte(a, 'K') || !routeByte(a, 'D') {
							t.Fatal("no commit")
						}
					} else {
						a.Close()
					}
				} else {
					var v [1]byte
					if _, err := io.ReadFull(a, v[:]); err == nil {
						t.Fatal("unproved or revoked path was accepted")
					}
				}
			}
			<-done
			if h.direct.Load() == (scenario == "commit") || h.registrations.Load() != 0 || len(f.pathReservations) != 0 {
				t.Fatalf("route or released registrations are incorrect for %s", scenario)
			}
		})
	}
}

func TestDesktopFailoverCommitsOnFreshPairedConnection(t *testing.T) {
	var key [32]byte
	key[0] = 47
	peer := binding{ip: netip.MustParseAddr("192.0.2.64"), key: base64.StdEncoding.EncodeToString(key[:])}
	peer.alias = pairingAddress(peer.key)
	for _, scenario := range []string{"same reservation", "wrong ticket"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			host := &recoveryTestPeer{trialPipe: &trialPipe{peer: peer}, proof: make(chan struct{})}
			controller := &recoveryTestPeer{trialPipe: &trialPipe{peer: peer}}
			host.direct.Store(true)
			controller.direct.Store(true)
			f := &streamForwarder{ctx: ctx, sourceFor: func(ip netip.Addr) (netip.Addr, bool) {
				return peer.alias, ip == peer.ip
			}, videoPeers: map[netip.Addr]int{peer.ip: 1}}
			closed := make(chan struct{}, 2)
			openCount := 0
			controller.dial = func() (net.Conn, error) {
				openCount++
				local, remote := net.Pipe()
				go func() {
					defer func() { closed <- struct{}{} }()
					defer remote.Close()
					f.answerPathTrial(remote, host, peer.ip, peer.alias, func() {})
				}()
				return local, nil
			}
			var tokens recoveryTokens
			for i := range tokens {
				rand.Read(tokens[i][:])
			}
			var ticket [32]byte
			rand.Read(ticket[:])
			old, err := reservePathControl(ctx, controller, peer, true, tokens, ticket[:])
			if err != nil {
				t.Fatal(err)
			}
			defer old.Close()
			// The primary connection can no longer deliver a heartbeat or a commit.
			old.Close()
			close(host.proof)
			if scenario == "wrong ticket" {
				ticket[0] ^= 1
			}
			keep := promoteFreshPath(ctx, controller, peer, true, ticket, func() bool { return true })
			cancel()
			for range openCount {
				<-closed
			}
			wantCommit := scenario == "same reservation"
			if openCount != 2 || keep != wantCommit || host.direct.Load() == wantCommit || controller.direct.Load() == wantCommit {
				t.Fatalf("connections %d, committed %v, routes direct: host %v, controller %v", openCount, keep, host.direct.Load(), controller.direct.Load())
			}
			if host.registrations.Load() != 0 || len(f.pathReservations) != 0 {
				t.Fatal("the previous session left a reservation or probes behind")
			}
		})
	}
}

func TestDesktopFailoverQuietScreenWithReachablePeer(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	b := binding{ip: netip.MustParseAddr("192.0.2.41"), key: "paired"}
	n := &recoveryTestPeer{trialPipe: &trialPipe{peer: b}}
	n.direct.Store(true)
	probes := make(chan struct{}, 4)
	n.dial = func() (net.Conn, error) {
		a, c := net.Pipe()
		c.Close()
		probes <- struct{}{}
		return a, nil
	}
	a, c := net.Pipe()
	defer a.Close()
	defer c.Close()
	done := make(chan bool, 1)
	go func() {
		done <- primaryRouteLost(ctx, c, n, b, true, func() bool { return false }, func() bool { return true }, func() bool { return false })
	}()
	deadline := time.After(3 * time.Second)
	for range 2 {
		select {
		case <-probes:
		case <-deadline:
			t.Fatal("idle screen did not check paired route")
		}
	}
	cancel()
	if <-done {
		t.Fatal("a quiet reachable desktop was switched")
	}
}
