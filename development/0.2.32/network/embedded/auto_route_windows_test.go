package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/netbirdio/netbird/client/internal/peer"
	"github.com/netbirdio/netbird/client/internal/relay"
)

func TestDesktopRouteDecisions(t *testing.T) {
	for _, tc := range []struct {
		name    string
		current string
		paths   map[string]routeQuality
		want    string
		visits  []string
	}{
		{"healthy existing direct stays", "", map[string]routeQuality{"": {[]int{2, 3, 2}, true}}, "", []string{""}},
		{"12 ms direct still compares alternatives", "", map[string]routeQuality{"": {[]int{12, 13, 12}, true}, "wired": {[]int{3, 4, 3}, true}}, "wired", []string{"", "wired"}},
		{"uneven fast direct still compares alternatives", "", map[string]routeQuality{"": {[]int{1, 1, 6}, true}, "wired": {[]int{2, 2, 2}, true}}, "wired", []string{"", "wired"}},
		{"relay within 4 ms when direct exceeds the goal", "", map[string]routeQuality{"": {[]int{5, 5, 5}, true}, "wired": {[]int{4, 4, 4}, false}}, "wired", []string{"", "wired", "wireless"}},
		{"4 ms direct replaces fast relay", "", map[string]routeQuality{"": {[]int{2, 2, 2}, false}, "wired": {[]int{4, 4, 4}, true}}, "wired", []string{"", "wired"}},
		{"4 ms direct stays ahead of relay", "", map[string]routeQuality{"": {[]int{4, 4, 4}, true}, "wired": {[]int{2, 2, 2}, false}}, "", []string{""}},
		{"one direct sample past 4 ms loses to a verified relay", "", map[string]routeQuality{"": {[]int{4, 4, 4}, false}, "wired": {[]int{2, 3, 5}, true}}, "", []string{"", "wired", "wireless"}},
		{"wired direct ahead of slow VPN", "", map[string]routeQuality{"": {[]int{830, 900, 860}, false}, "wired": {[]int{2, 1, 1}, true}}, "wired", []string{"", "wired"}},
		{"one fast reply cannot displace a confirmed slow path", "", map[string]routeQuality{"": {[]int{550, 610, 580}, false}, "wired": {[]int{2}, true}}, "", []string{"", "wired", "wireless"}},
		{"stable wireless over lossy wired", "", map[string]routeQuality{"": {[]int{841, 894, 860}, false}, "wired": {[]int{3}, true}, "wireless": {[]int{18, 19, 20}, true}}, "wireless", []string{"", "wired", "wireless"}},
		{"fast relay over jittery direct", "", map[string]routeQuality{"": {[]int{19, 20, 20}, false}, "wired": {[]int{15, 31, 180}, true}}, "", []string{"", "wired", "wireless"}},
		{"lost wired route falls back to relay", "wired", map[string]routeQuality{"": {[]int{24, 23, 22}, false}}, "", []string{"wired", "", "wireless"}},
		{"ICMP filtered keeps original", "", map[string]routeQuality{}, "", []string{"", "wired", "wireless"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var visits []string
			var selected string
			err := selectDesktopEgress(t.Context(), tc.current, []string{"", "wired", "wireless"}, false, func(name string) (routeQuality, error) {
				visits = append(visits, name)
				q, ok := tc.paths[name]
				if !ok {
					return q, errRouteUnavailable
				}
				return q, nil
			}, func(name string) error { selected = name; return nil })
			if err != nil || selected != tc.want || !slices.Equal(visits, tc.visits) {
				t.Fatalf("selected %q, visited %q, err %v", selected, visits, err)
			}
		})
	}
}

type delayedDesktopDial struct {
	delays  []time.Duration
	count   int
	invalid atomic.Bool
}

func (d *delayedDesktopDial) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if network != "tcp" || addr != "192.0.2.24:47989" || d.count >= len(d.delays) {
		return nil, errors.New("unexpected probe")
	}
	delay := d.delays[d.count]
	d.count++
	select {
	case <-time.After(delay):
		left, right := net.Pipe()
		go func() {
			defer right.Close()
			request, err := http.ReadRequest(bufio.NewReader(right))
			if err != nil || request.URL.Path != "/serverinfo" || d.invalid.Load() {
				return
			}
			response := "HTTP/1.1 200 OK\r\nConnection: close\r\n\r\n<root status_code=\"200\"><uniqueid>desktop</uniqueid></root>"
			_, _ = io.WriteString(right, response)
		}()
		return left, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestStartupDesktopProbe(t *testing.T) {
	relay := peerPath{relay: "relay", protocol: "ws"}
	direct := peerPath{direct: true, remoteEndpoint: "192.0.2.24:1234"}
	other := peerPath{direct: true, remoteEndpoint: "192.0.2.24:4321"}
	for _, tc := range []struct {
		name    string
		ms      []int
		paths   []peerPath
		revoked bool
		want    string
	}{
		{name: "healthy", ms: []int{4}, paths: []peerPath{direct}, want: "ready"},
		{name: "working relay starts from its first handshake", ms: []int{626}, paths: []peerPath{relay}, want: "ready"},
		{name: "slow relay can still confirm the desktop", ms: []int{1100}, paths: []peerPath{relay}, want: "ready"},
		{name: "stable relay connection timeout", ms: []int{2000}, paths: []peerPath{relay}, want: "desktopTimeout"},
		{name: "direct path after relay handshake", ms: []int{500, 3}, paths: []peerPath{relay, direct}, want: "ready"},
		{name: "direct path after old relay timed out", ms: []int{2000, 3}, paths: []peerPath{relay, direct}, want: "ready"},
		{name: "second path change goes to route selection", ms: []int{500, 3}, paths: []peerPath{relay, direct, other}, want: "pathChanged"},
		{name: "peer is no longer verified", ms: []int{500}, paths: []peerPath{relay, direct}, revoked: true, want: "pathChanged"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				d := delayedDesktopDial{}
				for _, ms := range tc.ms {
					d.delays = append(d.delays, time.Duration(ms)*time.Millisecond)
				}
				b := binding{ip: netip.MustParseAddr("192.0.2.24"), key: "selected"}
				got := probeDesktopRoute(t.Context(), &d, b, func(peer binding) (peerPath, bool) {
					return tc.paths[min(d.count, len(tc.paths)-1)], peer == b && (!tc.revoked || d.count == 0)
				})
				if got.status != tc.want || d.count != len(tc.ms) {
					t.Fatalf("got %+v, probes %d", got, d.count)
				}
				if got.status == "ready" && got.path != tc.paths[len(tc.paths)-1] {
					t.Fatalf("readiness attributed to the wrong path: %+v", got.path)
				}
			})
		})
	}
}

func TestDesktopRouteWaitsForValidServiceReply(t *testing.T) {
	for _, tc := range []struct {
		name   string
		delay  time.Duration
		direct bool
	}{
		{"direct", time.Millisecond, true},
		{"slow relay", 626 * time.Millisecond, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				target := binding{ip: netip.MustParseAddr("192.0.2.24"), key: "selected"}
				current := func(b binding) (peerPath, bool) { return peerPath{direct: tc.direct}, b == target }
				dial := &delayedDesktopDial{delays: []time.Duration{tc.delay}}
				dial.invalid.Store(true)
				result := probeDesktopRoute(t.Context(), dial, target, current)
				if result.status != "desktopPending" || dial.count != 1 {
					t.Fatalf("a connected socket without desktop metadata was treated as ready: %+v", result)
				}
			})
		})
	}
}

func TestDesktopRouteReadingRequiresMetadataOnTheSamePath(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		delay                  time.Duration
		invalid, changed, want bool
		known                  bool
	}{
		{name: "HTTP desktop response", delay: 450 * time.Millisecond, want: true, known: true},
		{name: "TCP accepts but sends no desktop metadata", delay: time.Millisecond, invalid: true, known: true},
		{name: "peer tunnel responds but desktop TCP times out", delay: 4 * time.Second, known: true},
		{name: "desktop response came from the previous transport", delay: time.Millisecond, changed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := binding{ip: netip.MustParseAddr("192.0.2.24"), key: "selected"}
				dialer := &delayedDesktopDial{delays: []time.Duration{tc.delay}}
				dialer.invalid.Store(tc.invalid)
				before := peerPath{protocol: "ws", relay: "relay"}
				path := func(peer binding) (peerPath, bool) {
					if tc.changed && dialer.count > 0 {
						return peerPath{direct: true}, peer == b
					}
					return before, peer == b
				}
				input := routeReading{routeQuality: routeQuality{samples: []int{1, 2, 1}}, path: peerPath{protocol: "ws", relay: "relay"}, known: true}
				reading := checkDesktopReading(t.Context(), dialer, b, path, input)
				if reading.desktopReady != tc.want || reading.known != tc.known || dialer.count != 1 {
					t.Fatalf("desktop readiness = %+v after %d probes", reading, dialer.count)
				}
			})
		})
	}
}

func TestDesktopReadingDoesNotBorrowRTTAfterDirectEndpointChanges(t *testing.T) {
	before := peerPath{direct: true, localEndpoint: "192.0.2.10:1234", remoteEndpoint: "192.0.2.24:1234"}
	for _, tc := range []struct {
		name string
		path peerPath
		want []int
	}{
		{"same endpoints", before, []int{2, 3, 4}},
		{"different local endpoint", peerPath{direct: true, localEndpoint: "192.0.2.11:1234", remoteEndpoint: before.remoteEndpoint}, []int{450}},
		{"different remote endpoint", peerPath{direct: true, localEndpoint: before.localEndpoint, remoteEndpoint: "192.0.2.25:1234"}, []int{450}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := binding{ip: netip.MustParseAddr("192.0.2.24"), key: "selected"}
				dial := &delayedDesktopDial{delays: []time.Duration{450 * time.Millisecond}}
				original := routeReading{routeQuality: routeQuality{samples: []int{2, 3, 4}, direct: true}, path: before, known: true}
				reading := checkDesktopReading(t.Context(), dial, b, func(peer binding) (peerPath, bool) { return tc.path, peer == b }, original)
				if !reading.desktopReady || reading.path != tc.path || !slices.Equal(reading.samples, tc.want) {
					t.Fatalf("desktop reading = %+v, want samples %v on known path", reading, tc.want)
				}
			})
		})
	}
}

func TestDesktopEgressSkipsFastTunnelWithoutDesktopResponse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := binding{ip: netip.MustParseAddr("192.0.2.24"), key: "selected"}
		paths := map[string]struct {
			path    peerPath
			reading routeReading
			works   bool
		}{
			"wired": {peerPath{direct: true}, routeReading{routeQuality: routeQuality{[]int{1, 2, 1}, true}, path: peerPath{direct: true}, known: true}, false},
			"wireless": {peerPath{protocol: "ws", relay: "test"},
				routeReading{routeQuality: routeQuality{[]int{480, 490, 485}, false}, path: peerPath{protocol: "ws", relay: "test"}, known: true}, true},
		}
		var chosen string
		err := selectDesktopEgress(t.Context(), "wired", []string{"wired", "wireless"}, false, func(name string) (routeQuality, error) {
			entry := paths[name]
			dialer := &delayedDesktopDial{delays: []time.Duration{480 * time.Millisecond}}
			dialer.invalid.Store(!entry.works)
			reading := checkDesktopReading(t.Context(), dialer, b, func(peer binding) (peerPath, bool) { return entry.path, peer == b }, entry.reading)
			return desktopRouteQuality(reading, nil)
		}, func(name string) error { chosen = name; return nil })
		if err != nil || chosen != "wireless" {
			t.Fatalf("selected %q, err %v", chosen, err)
		}
	})
}

func TestRecoverEstablishedDirectDesktop(t *testing.T) {
	for _, tc := range []struct {
		name                            string
		delay                           time.Duration
		direct, changed, invalid, ready bool
		dials                           int
	}{
		{name: "restored direct receiver", delay: 6 * time.Millisecond, direct: true, ready: true, dials: 1},
		{name: "relay still compares routes"},
		{name: "same socket without desktop metadata is not ready", direct: true, invalid: true, dials: 1},
		{name: "slow direct falls back to route selection", delay: time.Second, direct: true, dials: 1},
		{name: "route changed while checking the receiver", direct: true, changed: true, dials: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				dial := &delayedDesktopDial{delays: []time.Duration{tc.delay}}
				dial.invalid.Store(tc.invalid)
				target := binding{ip: netip.MustParseAddr("192.0.2.24"), key: "selected"}
				current := func(b binding) (peerPath, bool) {
					return peerPath{direct: tc.direct && (!tc.changed || dial.count == 0)}, b == target
				}
				start := time.Now()
				result := probeRestoredDirectDesktop(t.Context(), dial, target, current)
				if (result.status == "ready") != tc.ready || dial.count != tc.dials ||
					time.Since(start) > 90*time.Millisecond {
					t.Fatalf("result=%+v dials=%d elapsed=%v", result, dial.count, time.Since(start))
				}
			})
		})
	}
}

func TestDesktopServiceRetryAndPeerChange(t *testing.T) {
	endpoint := netip.MustParseAddrPort("192.0.2.24:47989")
	synctest.Test(t, func(t *testing.T) {
		dial := &delayedDesktopDial{delays: []time.Duration{time.Millisecond, time.Millisecond}}
		dial.invalid.Store(true)
		start := time.Now()
		time.AfterFunc(100*time.Millisecond, func() { dial.invalid.Store(false) })
		if err := waitDesktopService(t.Context(), dial, endpoint, func() bool { return true }); err != nil ||
			dial.count != 2 || time.Since(start) < 200*time.Millisecond {
			t.Fatalf("receiver did not become ready on the same connection path: probes=%d error=%v", dial.count, err)
		}
	})
	synctest.Test(t, func(t *testing.T) {
		dial := &delayedDesktopDial{delays: []time.Duration{time.Second}}
		var authorized atomic.Bool
		authorized.Store(true)
		time.AfterFunc(100*time.Millisecond, func() { authorized.Store(false) })
		if err := waitDesktopService(t.Context(), dial, endpoint, authorized.Load); !errors.Is(err, errDesktopPeerChanged) || dial.count != 1 {
			t.Fatalf("a reply from a no-longer authorized device was accepted: probes=%d error=%v", dial.count, err)
		}
	})
}

func TestReceiveBridgeBindFailureAndRetry(t *testing.T) {
	usePrivateStreamPorts(t)
	addr := netip.MustParseAddr("192.0.2.24")
	n := loopStreamNetwork{overlay: addr}
	var replies []response
	l := link{ctx: t.Context(), self: addr, emit: func(r response) { replies = append(replies, r) }}
	other, err := n.ListenTCP(netip.AddrPortFrom(addr, streamTCP[1]).String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Close() })
	if l.openReceiveBridge(n) || l.host != nil || len(replies) != 1 || replies[0].Kind != "shareUnavailable" {
		t.Fatal("an occupied receive port must report a receiver-only failure")
	}
	if err := other.Close(); err != nil {
		t.Fatal(err)
	}
	if !l.openReceiveBridge(n) || l.host == nil || len(replies) != 1 {
		t.Fatal("after the conflicting port was released the bridge did not reopen cleanly")
	}
	l.host.Close()
}

func TestMeasuredRelaySelection(t *testing.T) {
	baseline := routeReading{routeQuality: routeQuality{[]int{25, 24, 25}, false}, path: peerPath{protocol: "quic", relay: "relay"}, known: true, desktopReady: true}
	for _, tc := range []struct {
		name  string
		other routeReading
		want  string
	}{
		{"faster WebSocket", routeReading{routeQuality: routeQuality{[]int{8, 8, 9}, false}, path: peerPath{protocol: "ws", relay: "relay"}, known: true, desktopReady: true}, "ws"},
		{"new direct path", routeReading{routeQuality: routeQuality{[]int{3, 3, 4}, true}, known: true, desktopReady: true}, "ws"},
		{"fallback was still QUIC", routeReading{routeQuality: routeQuality{[]int{5, 5, 5}, false}, path: peerPath{protocol: "quic", relay: "relay"}, known: true, desktopReady: true}, "quic"},
		{"only one reply", routeReading{routeQuality: routeQuality{[]int{1}, false}, path: peerPath{protocol: "ws", relay: "relay"}, known: true, desktopReady: true}, "quic"},
		{"one millisecond is noise", routeReading{routeQuality: routeQuality{[]int{24, 24, 24}, false}, path: peerPath{protocol: "ws", relay: "relay"}, known: true, desktopReady: true}, "quic"},
		{"faster tunnel without desktop service", routeReading{routeQuality: routeQuality{[]int{1, 1, 1}, false}, path: peerPath{protocol: "ws", relay: "relay"}, known: true}, "quic"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := compareRelay(baseline, func(which string) (routeReading, error) {
				if which != "ws" {
					t.Fatal(which)
				}
				return tc.other, nil
			})
			if err != nil || got != tc.want {
				t.Fatalf("got %q, %v", got, err)
			}
		})
	}
	for _, b := range []routeReading{{routeQuality: routeQuality{[]int{3, 4, 4}, false}, path: peerPath{protocol: "ws", relay: "relay"}, known: true, desktopReady: true}, {routeQuality: routeQuality{[]int{30, 30, 30}, false}, known: true}} {
		_, err := compareRelay(b, func(string) (routeReading, error) { t.Fatal("unneeded protocol trial"); return routeReading{}, nil })
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := compareRelay(baseline, func(string) (routeReading, error) { return routeReading{}, errReauthRequired }); !errors.Is(err, errReauthRequired) {
		t.Fatal("authorization failure was hidden")
	}
	t.Setenv(relayTransportEnv, "ws")
	pinned := link{configuredRelay: "ws"}
	if err := pinned.setRelayPreference("quic"); err != nil || os.Getenv(relayTransportEnv) != "ws" {
		t.Fatal("external policy was changed")
	}
}

func TestRelayTrialCanRecoverDesktopBehindAHealthyTunnel(t *testing.T) {
	base := routeReading{routeQuality: routeQuality{[]int{1, 1, 1}, false}, path: peerPath{protocol: "quic", relay: "relay"}, known: true}
	for _, tc := range []struct {
		protocol string
		ready    bool
		want     string
	}{
		{protocol: "ws", ready: true, want: "ws"},
		{protocol: "quic", ready: true, want: "quic"},
		{protocol: "ws", want: ""},
	} {
		mode, err := compareRelay(base, func(which string) (routeReading, error) {
			if which != "ws" {
				t.Fatalf("expected alternative relay despite quick pings, got %q", which)
			}
			return routeReading{routeQuality: routeQuality{[]int{650}, false}, path: peerPath{protocol: tc.protocol, relay: "relay"}, known: true, desktopReady: tc.ready}, nil
		})
		if err != nil || mode != tc.want {
			t.Fatalf("relay fallback got %q; expected %q: %v", mode, tc.want, err)
		}
	}
}

func TestSelectedPeerRelayProtocol(t *testing.T) {
	b := binding{ip: netip.MustParseAddr("192.0.2.14"), key: "selected"}
	s := peer.FullStatus{Peers: []peer.State{{IP: b.ip.String(), PubKey: b.key, ConnStatus: peer.StatusConnected, Relayed: true, RelayServerAddress: "rels://selected.example:443"}},
		Relays: []relay.ProbeResult{{URI: "rels://unrelated.example:443", Transport: "ws"}, {URI: "rels://selected.example:443", Transport: "quic"}}}
	if p, ok := connectedPath(s, b); !ok || p.direct || p.protocol != "quic" {
		t.Fatal(p, ok)
	}
	s.Relays[1].Err = errors.New("offline")
	if p, _ := connectedPath(s, b); p.protocol != "" {
		t.Fatal("unreachable or unrelated relay was attributed to the peer")
	}
	s.Peers[0].PubKey = "changed"
	if _, ok := connectedPath(s, b); ok {
		t.Fatal("unexpected peer identity")
	}
}

func TestRelayTrialReuse(t *testing.T) {
	now := time.Now()
	q := routeReading{routeQuality: routeQuality{[]int{19, 20, 20}, false}, path: peerPath{protocol: "ws", relay: "first"}, known: true, desktopReady: true}
	trial := relayTrial{"peer", "wired", "ws", "first", q.cost(), now}
	if !trial.recent("peer", "wired", q, now.Add(time.Minute)) || trial.recent("other", "wired", q, now) ||
		trial.recent("peer", "wireless", q, now) || trial.recent("peer", "wired", q, now.Add(2*time.Minute)) {
		t.Fatal("unexpected reuse")
	}
	q.path.relay = "second"
	if trial.recent("peer", "wired", q, now) {
		t.Fatal("a different relay server was not reconsidered")
	}
	q.path.relay = "first"
	q.samples = []int{31, 32, 33}
	if trial.recent("peer", "wired", q, now) {
		t.Fatal("degraded path was not reconsidered")
	}
}

func TestDesktopRouteStopsOnLostAuthority(t *testing.T) {
	for _, failure := range []error{errReauthRequired, errLocalRegistration, errors.New("changed peer identity")} {
		calls := 0
		err := selectDesktopEgress(context.Background(), "", []string{"wired", "wireless"}, false, func(name string) (routeQuality, error) {
			calls++
			if name == "" {
				return routeQuality{[]int{320, 318, 330}, false}, nil
			}
			return routeQuality{}, failure
		}, func(string) error { t.Fatal("restored on an authorization failure"); return nil })
		if !errors.Is(err, failure) || calls != 2 {
			t.Fatal("continued after losing authorization")
		}
	}
}

func TestDesktopRouteKeepsVerifiedFallbackOnTemporaryDirectoryFailure(t *testing.T) {
	var visited []string
	var restored []string
	err := selectDesktopEgress(t.Context(), "", []string{"wired", "wireless"}, false, func(name string) (routeQuality, error) {
		visited = append(visited, name)
		switch name {
		case "":
			return routeQuality{[]int{541, 560, 569}, false}, nil
		case "wired":
			return routeQuality{}, errTemporarilyUnavailable
		default:
			return routeQuality{[]int{18, 19, 20}, true}, nil
		}
	}, func(name string) error {
		restored = append(restored, name)
		return nil
	})
	if err != nil || !slices.Equal(visited, []string{"", "wired", "wireless"}) || !slices.Equal(restored, []string{"wireless"}) {
		t.Fatalf("visited %q, restored %q, error %v", visited, restored, err)
	}
	base := routeReading{routeQuality: routeQuality{[]int{541, 560, 569}, false}, path: peerPath{protocol: "quic"}, desktopReady: true}
	protocol, err := compareRelay(base, func(string) (routeReading, error) {
		return routeReading{}, errTemporarilyUnavailable
	})
	if err != nil || protocol != base.path.protocol {
		t.Fatalf("temporary transport trial discarded the usable relay: %s, %v", protocol, err)
	}
}

func TestRecoveryAfterStreamReset(t *testing.T) {
	for _, tc := range []struct {
		name  string
		wired routeQuality
		want  string
	}{
		{"alternate wired path reaches peer", routeQuality{[]int{1, 2, 1}, true}, "wired"},
		{"no usable alternate keeps system route", routeQuality{}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var tried []string
			var selected string
			err := selectDesktopEgress(t.Context(), "", []string{"", "wired"}, true, func(name string) (routeQuality, error) {
				tried = append(tried, name)
				return tc.wired, nil
			}, func(name string) error { selected = name; return nil })
			if err != nil || selected != tc.want || !slices.Equal(tried, []string{"wired"}) {
				t.Fatalf("selected %q after trying %q: %v", selected, tried, err)
			}
		})
	}
}

func TestRecoveryRequiresExistingSelectedBridge(t *testing.T) {
	var got response
	link := &link{ctx: t.Context(), emit: func(r response) { got = r }}
	if err := link.handle(command{Op: "recover", ID: "offline-peer"}); err != nil ||
		got.Kind != "recoveryError" || got.ID != "offline-peer" || len(link.viewers) != 0 {
		t.Fatalf("Unexpected recovery for a disconnected peer: %+v (%v)", got, err)
	}
}
