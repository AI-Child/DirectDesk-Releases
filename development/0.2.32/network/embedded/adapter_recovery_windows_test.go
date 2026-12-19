package main

import (
	"context"
	nbpeer "github.com/netbirdio/netbird/client/internal/peer"
	"io"
	"net"
	"net/netip"
	"slices"
	"testing"
	"time"

	nbnet "github.com/netbirdio/netbird/client/net"
	"golang.org/x/sys/windows"
)

func TestAdapterRecoveryRequiresFreshMatchingInterface(t *testing.T) {
	now := time.Now()
	wifi := desktopAdapter{"wifi", 5, netip.MustParseAddr("192.0.2.20")}
	wired := desktopAdapter{"wired", 7, netip.MustParseAddr("192.0.2.21")}
	changed := wifi
	changed.source = netip.MustParseAddr("192.0.2.25")
	r := &adapterRecovery{verified: []measuredAdapter{{wifi, 5, now}, {wired, 19, now}}}
	remaining := []desktopAdapter{changed, wired}
	if r.best(now, remaining) != wired || r.best(now.Add(adapterHintLifetime), remaining) != (desktopAdapter{}) || r.best(now.Add(-time.Second), remaining) != (desktopAdapter{}) {
		t.Fatal("unusable adapter receipt was reused")
	}
	available := []desktopAdapter{wired, wifi}
	picked := r.best(now, available)
	if picked != wifi || !slices.Equal(desktopEgresses(available, picked), []string{"wifi", "", "wired"}) {
		t.Fatal("the measured adapter did not lead the recovery candidates")
	}
	if got := desktopEgresses(remaining, wifi); !slices.Equal(got, []string{"", "wifi", "wired"}) {
		t.Fatal(got)
	}
	for _, tc := range []struct {
		available bool
		chosen    string
		order     []string
	}{
		{true, "wifi", []string{"wifi"}}, {false, "", []string{"wifi", ""}},
	} {
		var order []string
		var chosen string
		err := selectDesktopEgress(t.Context(), "wired", desktopEgresses(available, picked), true, func(name string) (routeQuality, error) {
			order = append(order, name)
			if !tc.available && name == "wifi" {
				return routeQuality{}, errRouteUnavailable
			}
			return routeQuality{samples: []int{1, 2, 1}, direct: true}, nil
		}, func(name string) error { chosen = name; return nil })
		if err != nil || chosen != tc.chosen || !slices.Equal(order, tc.order) {
			t.Fatalf("got %s %v %v", chosen, order, err)
		}
	}
}

func TestAdapterProbeWindowsInterfaceSocket(t *testing.T) {
	ips, err := net.Interfaces()
	if err != nil {
		t.Fatal(err)
	}
	for _, iface := range ips {
		if iface.Flags&net.FlagLoopback == 0 {
			continue
		}
		server, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		defer server.Close()
		alt := netip.MustParseAddr("127.0.0.2")
		dst := server.LocalAddr().(*net.UDPAddr).AddrPort()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		out, err := nbnet.DialDesktopAdapter(ctx, iface.Index, alt, dst)
		if err != nil {
			t.Fatal(err)
		}
		defer out.Close()
		raw, err := out.(*net.UDPConn).SyscallConn()
		if err != nil {
			t.Fatal(err)
		}
		var index int
		var optErr error
		if e := raw.Control(func(fd uintptr) {
			index, optErr = windows.GetsockoptInt(windows.Handle(fd), windows.IPPROTO_IP, nbnet.IpUnicastIf)
		}); e != nil || optErr != nil || index != iface.Index {
			t.Fatalf("wrong interface: %d, %v, %v", index, e, optErr)
		}
		if _, err = out.Write([]byte("probe")); err != nil {
			t.Fatal(err)
		}
		_ = server.SetReadDeadline(time.Now().Add(time.Second))
		var buf [16]byte
		n, src, err := server.ReadFromUDPAddrPort(buf[:])
		if err != nil || src.Addr().Unmap() != alt || string(buf[:n]) != "probe" {
			t.Fatalf("incorrect source: %s (%v)", src, err)
		}
		return
	}
	t.Fatal("no Windows loopback interface")
}

func TestAdapterSwitchNeedsSustainedMeasuredGain(t *testing.T) {
	for _, tc := range []struct {
		old     int
		spare   []int
		improve bool
	}{
		{4, []int{1, 1, 1}, false}, {5, []int{4, 4, 4}, true}, {6, []int{2, 4, 5}, false},
		{11, []int{7, 7, 7}, true}, {40, []int{33, 33, 33}, false},
		{14, []int{2, 2, 32}, false}, {20, []int{1, 1}, false}, {14, []int{3, 4, 4}, true},
	} {
		if got := adapterImproves(tc.old, tc.spare); got != tc.improve {
			t.Fatalf("%d %v: %v", tc.old, tc.spare, got)
		}
	}
}

func TestAdapterHeartbeatIncludesMeasuredJitter(t *testing.T) {
	for _, tc := range []struct {
		s  []int
		ms int
	}{{nil, 2500}, {[]int{1, 4, 1}, 950}, {[]int{50, 200, 90}, 1200}, {[]int{700, 2, 40}, 2500}} {
		if got := adapterHeartbeatTimeout(tc.s); got != time.Duration(tc.ms)*time.Millisecond {
			t.Fatalf("timeout %v for %v", got, tc.s)
		}
	}
}

type legacyAdapterFixture struct{ requests chan net.Conn }

func (legacyAdapterFixture) DesktopAdapterPath(netip.Addr, string, string) *nbpeer.DesktopAdapterPath {
	return nil
}
func (f legacyAdapterFixture) DialContext(ctx context.Context, _, _ string) (net.Conn, error) {
	a, b := net.Pipe()
	select {
	case f.requests <- b:
		return a, nil
	case <-ctx.Done():
		a.Close()
		b.Close()
		return nil, ctx.Err()
	}
}

func TestOlderAdapterHostKeepsItsRecoveryMeasurement(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	fixture := legacyAdapterFixture{make(chan net.Conn, 2)}
	udp, hostUDP := net.Pipe()
	defer udp.Close()
	defer hostUDP.Close()
	finished := make(chan bool, 1)
	go func() {
		ok := false
		defer func() { finished <- ok }()
		next := func() net.Conn {
			select {
			case c := <-fixture.requests:
				return c
			case <-ctx.Done():
				return nil
			}
		}
		var req [5]byte
		c := next()
		if c == nil {
			return
		}
		_, err := io.ReadFull(c, req[:])
		c.Close()
		if err != nil || string(req[:4]) != "DDI2" {
			return
		}
		c = next()
		if c == nil {
			return
		}
		defer c.Close()
		deadline, _ := ctx.Deadline()
		c.SetDeadline(deadline)
		hostUDP.SetDeadline(deadline)
		if _, e := io.ReadFull(c, req[:]); e != nil || string(req[:4]) != "DDI1" || !writeRouteByte(c, 'A') {
			return
		}
		for range routeSamples {
			var tokens [32]byte
			if _, e := io.ReadFull(c, tokens[:]); e != nil || !writeRouteByte(c, 'Y') {
				return
			}
			var packet [20]byte
			if _, e := io.ReadFull(hostUDP, packet[:]); e != nil || string(packet[:4]) != "DDI1" || [16]byte(packet[4:]) != [16]byte(tokens[:16]) {
				return
			}
			copy(packet[4:], tokens[16:])
			if _, e := hostUDP.Write(packet[:]); e != nil {
				return
			}
		}
		ok = writeRouteByte(c, 'K')
	}()
	valid := func() bool { return true }
	got, _, lease := sampleDesktopAdapter(ctx, fixture, binding{ip: netip.MustParseAddr("100.64.0.2")}, &nbpeer.DesktopAdapterPath{Valid: valid}, udp, valid, true)
	if !<-finished || lease != nil || len(got) != routeSamples {
		t.Fatalf("legacy path returned %v or unexpectedly took over", got)
	}
}
