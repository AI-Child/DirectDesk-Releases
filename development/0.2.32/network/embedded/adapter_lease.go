package main

import (
	"context"
	"crypto/rand"
	"io"
	"net"
	"net/netip"
	"slices"
	"time"

	"github.com/netbirdio/netbird/client/internal/peer"
)

func adapterImproves(current int, candidate []int) bool {
	if current <= desktopTargetRTT || len(candidate) != routeSamples || slices.Min(candidate) <= 0 {
		return false
	}
	quality := routeQuality{samples: candidate, direct: true}
	if quality.meetsTarget() {
		return true
	}
	cost := quality.cost()
	return current-cost >= liveMinGainMs && cost*5 <= current*4
}

func medianAdapterRTT(samples []int) int {
	if len(samples) != routeSamples {
		return 0
	}
	ordered := slices.Clone(samples)
	slices.Sort(ordered)
	return ordered[1]
}

const (
	adapterCheckTimeout = 800 * time.Millisecond
	adapterHeartbeat    = 650 * time.Millisecond
)

// Three completed round trips on this encrypted adapter establish its timeout.
// On a new or heavily jittering path give the control packet more time.
func adapterHeartbeatTimeout(recent []int) time.Duration {
	if len(recent) < routeSamples {
		return 2500 * time.Millisecond
	}
	return time.Duration(min(2500, max(950, 4*slices.Max(recent)+400))) * time.Millisecond
}

func (f *streamForwarder) serveAdapterLease(c net.Conn, path *peer.DesktopAdapterPath, valid func() bool, promoted <-chan struct{}) {
	var previous time.Time
	var timely int
	for valid() && path.Direct() {
		idle := 4 * time.Second
		if timely >= routeSamples {
			idle = 2100 * time.Millisecond
		}
		if promoted != nil {
			select {
			case <-promoted:
			default:
				idle = adapterStandbyIdle
			}
		}
		_ = c.SetDeadline(time.Now().Add(idle))
		var op [1]byte
		if _, err := io.ReadFull(c, op[:]); err != nil || !valid() {
			return
		}
		switch op[0] {
		case 'G':
			if promoted == nil {
				return
			}
			timer := time.NewTimer(2 * time.Second)
			select {
			case <-promoted:
				timer.Stop()
			case <-f.ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
				return
			}
			if !valid() || !writeRouteByte(c, 'g') {
				return
			}
		case 'R':
			writeRouteByte(c, 'Y')
			return
		case 'H':
			now := time.Now()
			if !previous.IsZero() && now.Sub(previous) < 900*time.Millisecond {
				timely = min(routeSamples, timely+1)
			} else {
				timely = 0
			}
			previous = now
			if !writeRouteByte(c, 'Y') {
				return
			}
		case 'B':
			timely = 0
			var tokens [32]byte
			if _, err := io.ReadFull(c, tokens[:]); err != nil {
				return
			}
			exchange, release := path.Base([16]byte(tokens[16:]), [16]byte(tokens[:16]), valid)
			if release == nil {
				if !writeRouteByte(c, 'N') {
					return
				}
				continue
			}
			ctx, cancel := context.WithTimeout(f.ctx, adapterCheckTimeout)
			ok := writeRouteByte(c, 'Y') && exchange(ctx, false)
			cancel()
			release()
			result := byte('N')
			if ok {
				result = 'Y'
			}
			if !writeRouteByte(c, result) {
				return
			}
		default:
			return
		}
	}
}

func originalAdapterRTT(ctx context.Context, c net.Conn, path *peer.DesktopAdapterPath, valid func() bool) int {
	var tokens [32]byte
	rand.Read(tokens[:])
	exchange, release := path.Base([16]byte(tokens[:16]), [16]byte(tokens[16:]), valid)
	if release == nil {
		return 0
	}
	defer release()
	var request [33]byte
	request[0] = 'B'
	copy(request[1:], tokens[:])
	if n, err := c.Write(request[:]); err != nil || n != len(request) || !routeByte(c, 'Y') {
		return 0
	}
	probe, cancel := context.WithTimeout(ctx, adapterCheckTimeout)
	start := time.Now()
	ok := exchange(probe, true)
	elapsed := roundTripMillis(time.Since(start))
	cancel()
	if !routeByte(c, 'Y') || !ok {
		return 0
	}
	return elapsed
}

// The lease lives on the existing authenticated stream. Closing the desktop,
// loss of authorization or loss of the new return path restores normal WG I/O.
func keepDesktopAdapter(ctx context.Context, c, udp net.Conn, path *peer.DesktopAdapterPath, valid func() bool, standby *adapterStandby, started func()) {
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer stop()
	_ = c.SetDeadline(time.Now().Add(2500 * time.Millisecond))
	var proposal [33]byte
	proposal[0] = 'S'
	if standby != nil {
		proposal[0] = 'W'
	}
	rand.Read(proposal[1:])
	restore, forget := path.Base([16]byte(proposal[1:17]), [16]byte(proposal[17:]), valid)
	if forget == nil {
		return
	}
	defer forget()
	if !valid() {
		return
	}
	var activate func() bool
	var release func()
	if standby != nil {
		// Reserve the same peer on both ends before declaring this standby
		// available. A reverse-direction viewer can share the selected path.
		if path.Park == nil {
			return
		}
		activate, release = path.Park(udp)
		if release == nil {
			return
		}
	}
	active, orderly := false, false
	defer func() {
		if release != nil {
			release()
		}
		if active && !orderly && ctx.Err() == nil && valid() {
			// Media already uses the original local bind. Wake the remote
			// sender without waiting for its idle timeout or a TCP retry.
			budget, cancel := context.WithTimeout(ctx, adapterCheckTimeout)
			defer cancel()
			restore(budget, true)
		}
	}()
	if written, err := c.Write(proposal[:]); err != nil || written != len(proposal) || !routeByte(c, 'Y') {
		return
	}
	if standby != nil {
		if !writeRouteByte(c, 'C') || !routeByte(c, 'Y') {
			return
		}
		observed := readAdapterSource(c)
		if !observed.IsValid() || observed.Port() == 0 || !standby.wait(c, observed) || !valid() || !path.Direct() {
			return
		}
		_ = c.SetDeadline(time.Now().Add(2500 * time.Millisecond))
	}
	if standby == nil {
		activate, release = path.Arm(netip.AddrPort{}, udp)
		if release == nil {
			return
		}
	}
	if !valid() || !activate() {
		return
	}
	active = true
	if standby != nil {
		// A fresh packet wakes the peer even if this TCP flow is retransmitting.
		// A distinctive reply drains any outstanding keepalive acknowledgement.
		go standby.wake()
		if !writeRouteByte(c, 'G') {
			return
		}
		var reply [1]byte
		if _, err := io.ReadFull(c, reply[:]); err != nil {
			return
		}
		if reply[0] == 'Y' {
			if _, err := io.ReadFull(c, reply[:]); err != nil {
				return
			}
		}
		if reply[0] != 'g' {
			return
		}
	} else if !writeRouteByte(c, 'C') || !routeByte(c, 'Y') {
		return
	}
	if !valid() {
		return
	}
	started()
	beats := time.NewTicker(adapterHeartbeat)
	defer beats.Stop()
	var recent []int
	nextBase := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-beats.C:
		}
		if !valid() || !path.Direct() {
			return
		}
		_ = c.SetDeadline(time.Now().Add(adapterHeartbeatTimeout(recent)))
		start := time.Now()
		if !writeRouteByte(c, 'H') || !routeByte(c, 'Y') {
			return
		}
		recent = append(recent, roundTripMillis(time.Since(start)))
		if len(recent) > routeSamples {
			recent = recent[1:]
		}
		cost := medianAdapterRTT(recent)
		// A healthy alternative needs no traffic on the original NIC.
		if cost <= desktopTargetRTT || time.Now().Before(nextBase) {
			continue
		}
		nextBase = time.Now().Add(10 * time.Second)
		var base []int
		for range routeSamples {
			_ = c.SetDeadline(time.Now().Add(2500 * time.Millisecond))
			ms := originalAdapterRTT(ctx, c, path, valid)
			if ms <= 0 {
				break
			}
			base = append(base, ms)
		}
		if adapterImproves(cost, base) {
			orderly = writeRouteByte(c, 'R') && routeByte(c, 'Y')
			return
		}
	}
}
