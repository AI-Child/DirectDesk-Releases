package main

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"
)

// The independent client and host implementations exchange the real handshake
// over a byte stream, with no desktop data or operating-system network changes.
type trialPipe struct {
	peer   binding
	direct atomic.Bool
	dial   func() (net.Conn, error)
}

type versionProbePipe struct{ *trialPipe }

func (p versionProbePipe) PrepareDesktopStandbyProbe(netip.Addr, string, bool, [16]byte, [16]byte, func() bool) (func(context.Context, bool) bool, func()) {
	panic("no raw probe should be armed until both peers agree")
}

type delayedStandbyControl struct{ *trialPipe }

func (p delayedStandbyControl) DialContext(ctx context.Context, protocol, address string) (net.Conn, error) {
	timer := time.NewTimer(1100 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		return p.trialPipe.DialContext(ctx, protocol, address)
	}
}

func (p delayedStandbyControl) PrepareDesktopStandbyProbe(_ netip.Addr, _ string, _ bool,
	_, _ [16]byte, authorized func() bool) (func(context.Context, bool) bool, func()) {
	return func(ctx context.Context, _ bool) bool { return ctx.Err() == nil && authorized() }, func() {}
}

func TestStandbyProbeAcceptsSlowControlDial(t *testing.T) {
	peer := binding{ip: netip.MustParseAddr("192.0.2.25")}
	n := delayedStandbyControl{&trialPipe{peer: peer}}
	n.dial = func() (net.Conn, error) {
		local, remote := net.Pipe()
		go func() {
			defer remote.Close()
			var request [5]byte
			if _, err := io.ReadFull(remote, request[:]); err != nil || request != [5]byte{'D', 'D', 'P', '1', routeSamples} {
				return
			}
			if !writeRouteByte(remote, 'P') {
				return
			}
			for range routeSamples {
				var challenge [32]byte
				if _, err := io.ReadFull(remote, challenge[:]); err != nil || !writeRouteByte(remote, 'Y') {
					return
				}
			}
		}()
		return local, nil
	}
	authorized := func() bool { return true }
	budget, adaptiveDial := routeReviewTiming(1379)
	ctx, cancel := context.WithTimeout(t.Context(), budget)
	defer cancel()
	samples, handled := measureStandbyPath(ctx, n, peer, true, 550*time.Millisecond, desktopRouteDialTimeout, authorized)
	if !handled || len(samples) != 0 {
		t.Fatalf("baseline timeout should prevent any measurement: %v, handled %v", samples, handled)
	}
	samples, handled = measureStandbyPath(ctx, n, peer, true, 550*time.Millisecond, adaptiveDial, authorized)
	if !handled || len(samples) != routeSamples {
		t.Fatalf("adaptive timeout should collect every standby sample: %v, handled %v", samples, handled)
	}
}

func TestStandbyProbeVersionFallback(t *testing.T) {
	for _, mode := range []string{"older", "declined", "cancelled"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			n := versionProbePipe{&trialPipe{peer: binding{ip: netip.MustParseAddr("192.0.2.25")}}}
			done := make(chan struct{})
			n.dial = func() (net.Conn, error) {
				a, b := net.Pipe()
				go func() {
					defer close(done)
					defer b.Close()
					var v [5]byte
					if _, err := io.ReadFull(b, v[:]); err != nil || v != [5]byte{'D', 'D', 'P', '1', 3} {
						t.Error("unexpected capability request")
						return
					}
					switch mode {
					case "declined":
						writeRouteByte(b, 'N')
					case "cancelled":
						cancel()
					}
				}()
				return a, nil
			}
			values, handled := measureStandbyPath(ctx, n, n.peer, true, 100*time.Millisecond, desktopRouteDialTimeout, func() bool { return true })
			<-done
			if len(values) != 0 || handled != (mode != "older") {
				t.Fatalf("samples %v, handled %v", values, handled)
			}
		})
	}
}

func (p *trialPipe) DialContext(_ context.Context, protocol, address string) (net.Conn, error) {
	if protocol != "tcp" || address != netip.AddrPortFrom(p.peer.ip, desktopRoutePort()).String() {
		return nil, errors.New("unexpected destination")
	}
	return p.dial()
}
func (p *trialPipe) IdentityForIP(ip netip.Addr) (string, string, bool) {
	return p.peer.key, "", ip == p.peer.ip
}
func (p *trialPipe) BeginDesktopPathTrial(ip netip.Addr, key string, fromDirect, acceptSelected bool) (func(bool) bool, bool) {
	if ip != p.peer.ip || key != p.peer.key {
		return nil, false
	}
	if !p.direct.CompareAndSwap(fromDirect, !fromDirect) {
		return func(bool) bool { return true }, acceptSelected
	}
	return func(keep bool) bool {
		if !keep {
			p.direct.Store(fromDirect)
		}
		return true
	}, true
}

func TestPairedDesktopRouteNegotiation(t *testing.T) {
	var raw [32]byte
	raw[0] = 51
	key := base64.StdEncoding.EncodeToString(raw[:])
	peer := binding{ip: netip.MustParseAddr("192.0.2.44"), key: key, alias: pairingAddress(key)}
	for _, scenario := range []string{"keep", "remote already on target", "restore", "lost before final confirmation", "revoked after trial", "no stream", "wrong alias", "older host"} {
		t.Run(scenario, func(t *testing.T) {
			var allowed atomic.Bool
			allowed.Store(true)
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			host := &trialPipe{peer: peer}
			controller := &trialPipe{peer: peer}
			host.direct.Store(scenario != "remote already on target")
			controller.direct.Store(true)
			f := &streamForwarder{ctx: ctx, videoPeers: make(map[netip.Addr]int), sourceFor: func(ip netip.Addr) (netip.Addr, bool) { return peer.alias, allowed.Load() && ip == peer.ip }}
			if scenario != "no stream" {
				f.markDesktopVideo(peer.ip, 1)
			}
			hostDone := make(chan struct{})
			controller.dial = func() (net.Conn, error) {
				if scenario == "older host" {
					close(hostDone)
					return nil, errors.New("unavailable")
				}
				a, b := net.Pipe()
				alias := peer.alias
				if scenario == "wrong alias" {
					alias = netip.MustParseAddr("127.66.0.1")
				}
				go func() { defer close(hostDone); defer b.Close(); f.answerPathTrial(b, host, peer.ip, alias, func() {}) }()
				return a, nil
			}
			if scenario == "lost before final confirmation" {
				c, err := controller.dial()
				if err != nil {
					t.Fatal(err)
				}
				_ = c.SetDeadline(time.Now().Add(time.Second))
				if _, err = c.Write([]byte("DDR1\x01")); err != nil || !routeByte(c, 'Y') || !writeRouteByte(c, 'P') || !routeByte(c, 'Y') {
					t.Fatal("remote was not prepared")
				}
				_ = c.Close()
			} else {
				finish, ok := beginPairedPathTrial(ctx, controller, peer, true, desktopRouteDialTimeout)
				wantBegin := scenario == "keep" || scenario == "remote already on target" || scenario == "restore" || scenario == "revoked after trial"
				if ok != wantBegin {
					t.Fatalf("trial available=%v", ok)
				}
				if ok {
					if controller.direct.Load() || host.direct.Load() {
						t.Fatal("only one end tried the route")
					}
					if scenario == "revoked after trial" {
						allowed.Store(false)
					}
					succeeded := finish(scenario != "restore")
					if succeeded != (scenario != "revoked after trial") {
						t.Fatalf("outcome %v", succeeded)
					}
				}
			}
			select {
			case <-hostDone:
			case <-ctx.Done():
				t.Fatal("host negotiation did not stop")
			}
			wantDirect := scenario != "keep" && scenario != "remote already on target"
			if controller.direct.Load() != wantDirect || host.direct.Load() != wantDirect {
				t.Fatalf("final routes %v %v", controller.direct.Load(), host.direct.Load())
			}
		})
	}
}
