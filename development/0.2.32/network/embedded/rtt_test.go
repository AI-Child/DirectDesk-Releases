package main

import (
	"context"
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
)

func TestRoundTripLatencyDoesNotHideOverBudgetSamples(t *testing.T) {
	for _, tc := range []struct {
		elapsed time.Duration
		want    int
	}{
		{400 * time.Microsecond, 1},
		{4 * time.Millisecond, 4},
		{4*time.Millisecond + time.Nanosecond, 5},
		{4900 * time.Microsecond, 5},
	} {
		if got := roundTripMillis(tc.elapsed); got != tc.want {
			t.Fatalf("RTT %v reported as %d ms, want %d", tc.elapsed, got, tc.want)
		}
	}
}

type testRTTNetwork struct {
	streamNetwork
	dial func(context.Context, string, string) (net.Conn, error)
}

func (n testRTTNetwork) DialContext(ctx context.Context, proto, address string) (net.Conn, error) {
	return n.dial(ctx, proto, address)
}

func TestPeerRTTRejectsUnmatchedReply(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	ip := netip.MustParseAddr("192.0.2.41")
	network := testRTTNetwork{dial: func(_ context.Context, proto, address string) (net.Conn, error) {
		if proto != "ping4" || address != ip.String() {
			return nil, net.ErrClosed
		}
		client, peer := net.Pipe()
		go func() {
			defer peer.Close()
			var request [64]byte
			if _, err := peer.Read(request[:]); err == nil {
				other, _ := (&icmp.Message{Type: ipv4.ICMPTypeEchoReply, Body: &icmp.Echo{Seq: 1, Data: []byte("different probe")}}).Marshal(nil)
				_, _ = peer.Write(other)
			}
		}()
		return client, nil
	}}
	if measured := peerRTT(ctx, network, ip); measured != 0 {
		t.Fatalf("unrelated echo reported %d ms", measured)
	}
}

func TestPeerRTTWithFilteredICMP(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	ip := netip.MustParseAddr("192.0.2.42")
	network := testRTTNetwork{dial: func(ctx context.Context, proto, address string) (net.Conn, error) {
		if proto == "tcp" && address == netip.AddrPortFrom(ip, 47989).String() {
			client, remote := net.Pipe()
			_ = remote.Close()
			return client, nil
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	if measured := peerRTT(ctx, network, ip); measured <= 0 || ctx.Err() != nil {
		t.Fatalf("discovery handshake failed to supply RTT: %d", measured)
	}
}

func TestResponsivePingLeavesStandbyListenerIdle(t *testing.T) {
	var tcp atomic.Int32
	ip := netip.MustParseAddr("192.0.2.43")
	n := testRTTNetwork{dial: func(_ context.Context, proto, _ string) (net.Conn, error) {
		if proto != "ping4" {
			tcp.Add(1)
			return nil, net.ErrClosed
		}
		client, remote := net.Pipe()
		go func() {
			defer remote.Close()
			var buf [64]byte
			length, err := remote.Read(buf[:])
			if err != nil {
				return
			}
			request, err := icmp.ParseMessage(1, buf[:length])
			if err != nil {
				return
			}
			request.Type = ipv4.ICMPTypeEchoReply
			reply, err := request.Marshal(nil)
			if err == nil {
				_, _ = remote.Write(reply)
			}
		}()
		return client, nil
	}}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if rtt := peerRTT(ctx, n, ip); rtt < 1 || tcp.Load() != 0 {
		t.Fatalf("RTT %d, desktop probes %d", rtt, tcp.Load())
	}
}
