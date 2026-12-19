package main

import (
	"context"
	"net"
	"net/netip"
	"time"

	nbpeer "github.com/netbirdio/netbird/client/internal/peer"
)

const (
	adapterProofInterval = 9 * time.Second
	adapterStandbyIdle   = 30 * time.Second
)

type adapterStandby struct {
	wait func(net.Conn, netip.AddrPort) bool
	wake func()
}

func waitDesktopStandby(ctx context.Context, n desktopAdapterNetwork, peer binding, path *nbpeer.DesktopAdapterPath,
	control, socket net.Conn, observed netip.AddrPort, valid, videoRecent func() bool, requests <-chan int, checked func()) bool {
	lastProof := time.Now()
	nextProof := lastProof.Add(adapterProofInterval)
	var nextIdleProbe time.Time
	misses := 0
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for ctx.Err() == nil && valid() && path.Direct() {
		var slow int
		select {
		case <-ctx.Done():
			return false
		case slow = <-requests:
		case <-ticker.C:
		}
		if !valid() || !path.Direct() {
			return false
		}
		if time.Since(lastProof) >= adapterStandbyIdle-3*time.Second {
			return false
		}
		if videoRecent() {
			misses = 0
		} else if !time.Now().Before(nextIdleProbe) {
			if desktopPeerAnswers(ctx, n, peer) || videoRecent() {
				misses = 0
				nextIdleProbe = time.Now().Add(550 * time.Millisecond)
			} else {
				misses++
				nextIdleProbe = time.Time{}
				if misses >= 2 {
					return ctx.Err() == nil && valid() && path.Direct()
				}
			}
		}
		if slow == 0 && time.Now().Before(nextProof) {
			continue
		}
		budget, cancel := context.WithTimeout(ctx, 1250*time.Millisecond)
		samples, base, _ := sampleDesktopAdapter(budget, n, peer, path, socket, valid, false, observed)
		cancel()
		if len(samples) == routeSamples {
			lastProof = time.Now()
			nextProof = lastProof.Add(adapterProofInterval)
			if slow > 0 && adapterImproves(min(slow, medianAdapterRTT(base)), samples) {
				return true
			}
			// The control flow holds a short host lease. Its reply also proves
			// that the host still has the original standby registration.
			_ = control.SetDeadline(time.Now().Add(1100 * time.Millisecond))
			if !writeRouteByte(control, 'H') || !routeByte(control, 'Y') {
				if videoRecent() || desktopPeerAnswers(ctx, n, peer) {
					return false
				}
				misses = 1
			}
		} else if videoRecent() || desktopPeerAnswers(ctx, n, peer) {
			// Includes a different observed NAT port: a new reserve needs
			// three fresh challenges and its own authenticated host watch.
			return false
		} else {
			misses = 1
			nextProof = time.Now().Add(time.Second)
		}
		if slow > 0 {
			checked()
		}
	}
	return false
}
