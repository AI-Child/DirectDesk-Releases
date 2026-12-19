package main

import (
	"context"
	"net"
	"net/netip"
	"slices"
	"sort"
	"sync"
	"time"

	nbpeer "github.com/netbirdio/netbird/client/internal/peer"
	nbnet "github.com/netbirdio/netbird/client/net"
	"golang.zx2c4.com/wireguard/windows/tunnel/winipcfg"
)

type desktopAdapter struct {
	name   string
	index  int
	source netip.Addr
}

func desktopAdapters() []desktopAdapter {
	rows, err := winipcfg.GetIfTable2Ex(winipcfg.MibIfEntryNormalWithoutStatistics)
	if err != nil {
		return nil
	}
	var adapters []desktopAdapter
	for _, row := range rows {
		if row.OperStatus != winipcfg.IfOperStatusUp || row.InterfaceAndOperStatusFlags&winipcfg.IAOSFHardwareInterface == 0 || (row.Type != winipcfg.IfTypeEthernetCSMACD && row.Type != winipcfg.IfTypeIEEE80211) {
			continue
		}
		iface, err := net.InterfaceByIndex(int(row.InterfaceIndex))
		if err != nil {
			continue
		}
		addrs, _ := iface.Addrs()
		for _, addr := range addrs {
			prefix, err := netip.ParsePrefix(addr.String())
			if err == nil && prefix.Addr().Is4() && prefix.Addr().IsGlobalUnicast() {
				adapters = append(adapters, desktopAdapter{iface.Name, iface.Index, prefix.Addr()})
				break
			}
		}
	}
	sort.Slice(adapters, func(i, j int) bool { return adapters[i].name < adapters[j].name })
	return adapters
}

type measuredAdapter struct {
	device desktopAdapter
	cost   int
	at     time.Time
}

const adapterHintLifetime = 90 * time.Second

// This state belongs to one viewer and is discarded on manual disconnect.
type adapterRecovery struct {
	mu                    sync.Mutex
	last                  time.Time
	busy                  bool
	trying                bool
	pending               chan int
	elevated              int
	lastTrial, lastSample time.Time
	turn                  int
	verified              []measuredAdapter
}

func (r *adapterRecovery) hasCandidate() bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.busy
}

func (r *adapterRecovery) best(now time.Time, available []desktopAdapter) desktopAdapter {
	if r == nil {
		return desktopAdapter{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var best measuredAdapter
	for _, m := range r.verified {
		age := now.Sub(m.at)
		if age < 0 || age >= adapterHintLifetime || !slices.Contains(available, m.device) {
			continue
		}
		if best.at.IsZero() || m.cost < best.cost {
			best = m
		}
	}
	return best.device
}

// Distribution keys (adapter index and local address) matter for DHCP changes
// and an adapter that was removed and added again under the same Windows name.
func desktopEgresses(available []desktopAdapter, first desktopAdapter) []string {
	names := make([]string, 0, len(available)+1)
	if first.name != "" && slices.Contains(available, first) {
		names = append(names, first.name)
	}
	names = append(names, "")
	for _, a := range available {
		if a != first {
			names = append(names, a.name)
		}
	}
	return names
}

func defaultDesktopSource(ctx context.Context, target netip.AddrPort) netip.Addr {
	// Connecting a UDP socket asks Windows which source it would use. No
	// datagram is sent and the application does not change a route.
	c, err := (&net.Dialer{}).DialContext(ctx, "udp4", target.String())
	if err != nil {
		return netip.Addr{}
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).AddrPort().Addr().Unmap()
}

// Return true only while a sustained slowdown is being checked. The regular
// direct/relay review can proceed as soon as the alternate has been tried.
func (r *adapterRecovery) observe(ctx context.Context, n desktopAdapterNetwork, peer binding, active string, rtt int, videoRecent, valid func() bool) bool {
	if r == nil || ctx.Err() != nil {
		return false
	}
	now := time.Now()
	r.mu.Lock()
	if r.lastSample.IsZero() || now.Sub(r.lastSample) > 8*time.Second {
		r.elevated = 0
	}
	if r.lastSample.IsZero() || now.Sub(r.lastSample) >= 1500*time.Millisecond {
		r.lastSample = now
		if rtt > desktopTargetRTT {
			r.elevated = min(routeSamples, r.elevated+1)
		} else {
			r.elevated = 0
		}
	}
	try := r.elevated == routeSamples && rtt > desktopTargetRTT && now.Sub(r.lastTrial) >= 12*time.Second
	interval := 40 * time.Second
	if rtt >= liveSevereRTT {
		interval = 12 * time.Second
	}
	if r.busy && try && r.pending != nil {
		select {
		case r.pending <- rtt:
			r.lastTrial = now
			r.trying = true
		default:
		}
	}
	if r.busy || rtt < 0 || (!try && now.Sub(r.last) < interval) {
		trying := r.trying
		r.mu.Unlock()
		return trying
	}
	if try {
		r.lastTrial = now
	}
	r.last = now
	r.busy = true
	r.trying = try
	turn := r.turn
	r.turn++
	r.mu.Unlock()
	type candidate struct {
		device desktopAdapter
		path   *nbpeer.DesktopAdapterPath
	}
	var choices []candidate
	available := desktopAdapters()
	lookup, cancelLookup := context.WithTimeout(ctx, 300*time.Millisecond)
	if valid() {
		for i := range available {
			a := available[(i+turn)%len(available)]
			if a.name == active {
				continue
			}
			path := n.DesktopAdapterPath(peer.ip, peer.key, a.name)
			if path == nil || a.source.IsLoopback() != path.Remote.Addr().IsLoopback() {
				continue
			}
			if active == "" && defaultDesktopSource(lookup, path.Remote) == a.source {
				continue
			}
			choices = append(choices, candidate{a, path})
		}
	}
	cancelLookup()
	if len(choices) == 0 {
		r.mu.Lock()
		r.busy = false
		r.trying = false
		r.verified = nil
		r.mu.Unlock()
		return false
	}
	go func() {
		limit, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		var measured []measuredAdapter
		defer func() {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.busy = false
			r.trying = false
			r.pending = nil
			if ctx.Err() == nil {
				r.verified = measured
			}
		}()
		var best candidate
		var bestCost int
		var bestControl, bestSocket net.Conn
		for _, entry := range choices {
			if limit.Err() != nil || !valid() {
				break
			}
			a, path := entry.device, entry.path
			udp, err := nbnet.DialDesktopAdapter(limit, a.index, a.source, path.Remote)
			if err != nil {
				continue
			}
			samples, base, control := sampleDesktopAdapter(limit, n, peer, path, udp, valid, true)
			if len(samples) == routeSamples {
				measured = append(measured, measuredAdapter{a, (routeQuality{samples: samples, direct: true}).cost(), time.Now()})
			}
			if control != nil {
				cost := (routeQuality{samples: samples, direct: true}).cost()
				eligible := (!try && path.Direct()) || (try && adapterImproves(min(rtt, medianAdapterRTT(base)), samples))
				if eligible && (bestControl == nil || cost < bestCost) {
					if bestControl != nil {
						bestControl.Close()
						bestSocket.Close()
					}
					best, bestCost, bestControl, bestSocket = entry, cost, control, udp
					if cost == 1 {
						break
					}
					continue
				}
				control.Close()
			}
			udp.Close()
		}
		if bestControl != nil {
			defer bestControl.Close()
			defer bestSocket.Close()
			if valid() {
				var standby *adapterStandby
				if !try {
					requests := make(chan int, 1)
					standby = &adapterStandby{
						wait: func(control net.Conn, observed netip.AddrPort) bool {
							r.mu.Lock()
							r.pending = requests
							r.verified = slices.Clone(measured)
							r.mu.Unlock()
							checked := func() {
								r.mu.Lock()
								r.trying = false
								r.mu.Unlock()
							}
							ready := waitDesktopStandby(ctx, n, peer, best.path, control, bestSocket, observed, valid, videoRecent, requests, checked)
							if !ready && ctx.Err() == nil {
								r.mu.Lock()
								r.last = time.Now().Add(-35 * time.Second)
								r.mu.Unlock()
							}
							return ready
						},
						wake: func() { desktopPeerAnswers(ctx, n, peer) },
					}
				}
				keepDesktopAdapter(ctx, bestControl, bestSocket, best.path, valid, standby, func() {
					r.mu.Lock()
					r.trying = false
					r.pending = nil
					r.verified = slices.Clone(measured)
					r.mu.Unlock()
				})
			}
		}
	}()
	return try
}
