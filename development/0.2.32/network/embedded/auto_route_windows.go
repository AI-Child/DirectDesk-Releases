package main

import (
	"context"
	"errors"
	"net/netip"
	"os"
	"time"
)

const relayTransportEnv = "NB_RELAY_TRANSPORT"

var errRouteInUse = errors.New("正在使用现有线路。")

func transientDesktopRouteFailure(err error) bool {
	return errors.Is(err, errRouteUnavailable) || errors.Is(err, errTemporarilyUnavailable)
}

// Observe the current path first. Switching and restoring use the same
// authenticated device identity. A temporary transport or directory failure
// only rules out that candidate. A lost account or peer identity stops the trial.
func selectDesktopEgress(ctx context.Context, current string, candidates []string, recovering bool,
	observe func(string) (routeQuality, error), restore func(string) error) error {
	best := current
	var bestQuality routeQuality
	// A reset during the actual stream handshake outweighs a good ping on that
	// interface. Keep it as the fallback if no other interface reaches this peer.
	seen := map[string]bool{current: recovering}
	for _, name := range append([]string{current}, candidates...) {
		if seen[name] {
			continue
		}
		if ctx.Err() != nil {
			break
		}
		seen[name] = true
		quality, err := observe(name)
		if err != nil && !transientDesktopRouteFailure(err) {
			return err
		}
		if err == nil {
			complete := len(quality.samples) == routeSamples
			if len(bestQuality.samples) == routeSamples && !complete {
				continue
			}
			bestCost, cost := bestQuality.cost(), quality.cost()
			bestRank, rank := bestQuality.targetRank(), quality.targetRank()
			switch {
			case rank > bestRank:
				best, bestQuality = name, quality
			case rank < bestRank:
				// Keep the measured path with the better result against the latency goal.
			case cost < bestCost || (cost == bestCost && len(quality.samples) > 0 && quality.direct && !bestQuality.direct):
				best, bestQuality = name, quality
			}
			if quality.direct && quality.meetsTarget() {
				break
			}
		}
	}
	return restore(best)
}

func (l *link) useEgress(ctx context.Context, name, relayPreference string) error {
	if l.client != nil && l.egress == name && l.relayPreference == relayPreference {
		return nil
	}
	if len(l.viewers) != 0 || l.activePhoneView() != nil {
		return errRouteInUse
	}
	if l.host != nil {
		if !l.host.closeIfIdle() {
			return errRouteInUse
		}
		l.host = nil
	}
	l.clearBindings()
	if l.client != nil {
		stop, cancel := context.WithTimeout(l.ctx, 6*time.Second)
		err := l.client.Stop(stop)
		cancel()
		l.client = nil
		if err != nil {
			return errTemporarilyUnavailable
		}
	}
	if err := os.Setenv("DIRECTDESK_SESSION_EGRESS4", name); err != nil {
		return err
	}
	if err := l.setRelayPreference(relayPreference); err != nil {
		return err
	}
	l.egress = name
	start, cancel := context.WithTimeout(ctx, 9*time.Second)
	defer cancel()
	if err := l.startNetwork(start); err != nil {
		if errors.Is(err, errTemporarilyUnavailable) {
			return errRouteUnavailable
		}
		return err
	}
	return l.firstDirectory(&cloudRefresh{getProvider: provider}, false)
}

// Only this helper process changes its automatic preference. An externally
// configured policy belongs to the caller and is never rewritten.
func (l *link) setRelayPreference(preference string) error {
	if l.configuredRelay != "" {
		return nil
	}
	var err error
	if preference == "" {
		err = os.Unsetenv(relayTransportEnv)
	} else {
		err = os.Setenv(relayTransportEnv, "prefer-"+preference)
	}
	if err == nil {
		l.relayPreference = preference
	}
	return err
}

// A ready host can measure the current path without disturbing the listener.
// Reopen it after trying other interfaces only if it was idle and really closed.
func (l *link) chooseRouteWithStandby(id, key string, recovering bool, backup *adapterRecovery) error {
	listening := l.host != nil
	err := l.choosePeerRoute(id, key, recovering, backup)
	if errors.Is(err, errRouteInUse) {
		return nil
	}
	if !listening || l.host != nil || (err != nil && !errors.Is(err, errRouteUnavailable)) {
		return err
	}
	if l.client == nil || !l.self.Is4() || !time.Now().Before(l.validUntil) {
		return errTemporarilyUnavailable
	}
	// The outgoing route and the local listener have independent outcomes.
	// A bind error must not sign out a verified device or hide a usable route.
	l.openReceiveBridge(l.client)
	return err
}

func (l *link) openReceiveBridge(network streamNetwork) bool {
	tag := l.accountScope(l.token.Owner)
	notify := func(ip netip.Addr) {
		l.mu.RLock()
		var id string
		if time.Now().Before(l.validUntil) {
			for candidate, b := range l.bindings {
				if b.ip == ip {
					id = candidate
					break
				}
			}
		}
		l.mu.RUnlock()
		if id != "" {
			l.emit(response{Kind: "incomingDesktop", ID: id, AccountTag: tag})
		}
	}
	host, err := startStreamHost(l.ctx, network, l.self, notify, l.sourceFor)
	if err != nil {
		l.emit(response{Kind: "shareUnavailable"})
		return false
	}
	l.host = host
	l.listenForFiles(network, host)
	return true
}

// The new interface may register this computer before the network engine has
// installed the remote peer's key. Never open sockets from the previous binding.
func (l *link) verifiedRoutePeer(ctx context.Context, id, expectedKey string) (binding, error) {
	wait, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for l.client != nil && wait.Err() == nil {
		b, found := l.bindings[id]
		if found {
			if b.key != expectedKey {
				return binding{}, errors.New("设备身份已变更，请重新核对配对。")
			}
			if _, valid := l.sourceFor(b.ip); valid {
				return b, nil
			}
		}
		// Only refresh the account directory after the local engine knows the
		// selected key. The directory still decides whether this account owns it.
		status, err := l.client.Status()
		if err == nil {
			for _, p := range status.Peers {
				if p.PubKey != expectedKey {
					continue
				}
				key, _, known := l.client.IdentityForIP(parseIP(p.IP))
				if !known || key != expectedKey {
					continue
				}
				if err := l.refresh(false); err != nil {
					return binding{}, err
				}
				b, found = l.bindings[id]
				if !found {
					return binding{}, errRouteUnavailable
				}
				if b.key != expectedKey {
					return binding{}, errors.New("设备身份已变更，请重新核对配对。")
				}
				if _, valid := l.sourceFor(b.ip); valid {
					return b, nil
				}
				break
			}
		}
		select {
		case <-wait.Done():
			return binding{}, errRouteUnavailable
		case <-tick.C:
		}
	}
	return binding{}, errRouteUnavailable
}

type relayTrial struct {
	peerKey, adapter, protocol, relay string
	cost                              int
	at                                time.Time
}

func (r relayTrial) recent(key, adapter string, current routeReading, now time.Time) bool {
	return key == r.peerKey && adapter == r.adapter && current.path.protocol == r.protocol &&
		current.desktopReady && current.path.relay != "" && current.path.relay == r.relay &&
		len(current.samples) == routeSamples && now.Sub(r.at) >= 0 && now.Sub(r.at) < 2*time.Minute &&
		current.cost() <= r.cost+max(2, r.cost/5)
}

func (l *link) currentPeerPath(b binding) (peerPath, bool) {
	if l.client == nil {
		return peerPath{}, false
	}
	if _, ok := l.sourceFor(b.ip); !ok {
		return peerPath{}, false
	}
	return observedPeerPath(l.client, b)
}

type desktopProbe struct {
	status string
	path   peerPath
}

// After an established stream times out, a healthy direct path may already
// be back. Confirm the real desktop service before reopening the viewer.
// A failed fast check leaves the normal egress and relay trials in charge.
func probeRestoredDirectDesktop(ctx context.Context, network desktopDialer, b binding, current func(binding) (peerPath, bool)) desktopProbe {
	path, ok := current(b)
	if !ok || !path.direct {
		return desktopProbe{}
	}
	probe, stop := context.WithTimeout(ctx, 90*time.Millisecond)
	defer stop()
	endpoint := netip.AddrPortFrom(b.ip, streamTCP[1])
	if err := readDesktopReady(probe, network.DialContext, endpoint); err != nil || probe.Err() != nil {
		return desktopProbe{}
	}
	if after, ok := current(b); !ok || after != path {
		return desktopProbe{}
	}
	return desktopProbe{status: "ready", path: path}
}

// Start a usable desktop over the current path. An active stream can compare
// alternate paths without restarting the account network first.
func probeDesktopRoute(ctx context.Context, network desktopDialer, b binding, current func(binding) (peerPath, bool)) desktopProbe {
	path, ok := current(b)
	if !ok {
		return desktopProbe{status: "pathPending"}
	}
	result := probeDesktopPath(ctx, network, b, current, path)
	if result.status == "pathChanged" && ctx.Err() == nil {
		// ICE can install a new path during the old socket's handshake.
		// Verify it before restarting the account network for an adapter trial.
		if next, ok := current(b); ok && next != path {
			return probeDesktopPath(ctx, network, b, current, next)
		}
	}
	return result
}

func probeDesktopPath(ctx context.Context, network desktopDialer, b binding, current func(binding) (peerPath, bool), path peerPath) desktopProbe {
	endpoint := netip.AddrPortFrom(b.ip, streamTCP[1])
	dialTimeout := 850 * time.Millisecond
	if !path.direct {
		dialTimeout = 1250 * time.Millisecond
	}
	dial, cancel := context.WithTimeout(ctx, dialTimeout)
	c, err := network.DialContext(dial, "tcp", endpoint.String())
	timedOut := errors.Is(dial.Err(), context.DeadlineExceeded)
	cancel()
	if after, ok := current(b); !ok || after != path {
		if c != nil {
			_ = c.Close()
		}
		return desktopProbe{status: "pathChanged"}
	}
	if err != nil {
		if os.IsTimeout(err) || timedOut {
			return desktopProbe{status: "desktopTimeout"}
		}
		return desktopProbe{status: "routes"}
	}
	reply, stop := context.WithTimeout(ctx, desktopReplyTimeout)
	serviceErr := checkConnectedDesktop(reply, c, endpoint)
	stop()
	if after, ok := current(b); !ok || after != path {
		return desktopProbe{status: "pathChanged"}
	}
	if serviceErr != nil {
		return desktopProbe{status: "desktopPending", path: path}
	}
	return desktopProbe{status: "ready", path: path}
}

func measurePeerRoute(ctx context.Context, network streamNetwork, b binding, current func(binding) (peerPath, bool),
	warmUp bool, probeTimeout time.Duration) routeReading {
	// Give a newly started ICE connection time to converge. Use only the
	// authenticated remote peer's measurements, never a public speed-test host.
	warm, finish := context.WithTimeout(ctx, 3*time.Second)
	for warmUp {
		if path, ok := current(b); ok && path.direct {
			break
		}
		select {
		case <-warm.Done():
		case <-time.After(200 * time.Millisecond):
			continue
		}
		break
	}
	finish()
	// ICE or the relay transport may still change while we measure. Only keep
	// a sample whose two endpoints and transport match on both sides of the probe.
	var result routeReading
	stableAttempts := 0
	for attempt := 0; attempt < routeSamples+1 && ctx.Err() == nil; attempt++ {
		path, ok := current(b)
		if !ok {
			return routeReading{}
		}
		if !result.known || path != result.path {
			result = routeReading{routeQuality: routeQuality{direct: path.direct}, path: path, known: true}
			stableAttempts = 0
		}
		probe, done := context.WithTimeout(ctx, probeTimeout)
		ms := peerRTT(probe, network, b.ip)
		done()
		if after, ok := current(b); !ok || after != path {
			result = routeReading{}
			stableAttempts = 0
		} else {
			stableAttempts++
			if ms > 0 {
				result.samples = append(result.samples, ms)
			}
		}
		if stableAttempts == routeSamples || attempt == routeSamples {
			break
		}
		select {
		case <-ctx.Done():
			return result
		case <-time.After(75 * time.Millisecond):
		}
	}
	return result
}

// A live tunnel can answer ICMP while no desktop connection can get through it.
// Attribute the discovery response to the same authenticated path before using
// that path for the initial stream or a reconnect.
func checkDesktopReading(ctx context.Context, network desktopDialer, b binding,
	current func(binding) (peerPath, bool), reading routeReading) routeReading {
	path, ok := current(b)
	if !ok || ctx.Err() != nil {
		return routeReading{}
	}
	if !reading.known || reading.path != path {
		reading = routeReading{routeQuality: routeQuality{direct: path.direct}, path: path, known: true}
	}
	probe, stop := context.WithTimeout(ctx, desktopReplyTimeout)
	defer stop()
	start := time.Now()
	err := readDesktopReady(probe, network.DialContext, netip.AddrPortFrom(b.ip, streamTCP[1]))
	if after, ok := current(b); !ok || after != path {
		return routeReading{}
	}
	reading.desktopReady = err == nil && probe.Err() == nil
	if reading.desktopReady && len(reading.samples) == 0 {
		// If no network RTT is available, this slower measurement is enough to
		// keep a usable path eligible without treating it as a complete RTT sample.
		reading.samples = []int{roundTripMillis(time.Since(start))}
	}
	return reading
}

func desktopRouteQuality(reading routeReading, err error) (routeQuality, error) {
	if err == nil && !reading.desktopReady {
		return routeQuality{}, errRouteUnavailable
	}
	return reading.routeQuality, err
}

// The transport used by an unrelated service or the time to a nearby public
// relay says little about the RTT through it to this particular device.
func compareRelay(base routeReading, observe func(string) (routeReading, error)) (string, error) {
	if base.direct || (base.desktopReady && base.meetsTarget()) {
		return "", nil
	}
	var other string
	switch base.path.protocol {
	case "ws":
		other = "quic"
	case "quic":
		other = "ws"
	default:
		return "", nil
	}
	trial, err := observe(other)
	if err != nil && !transientDesktopRouteFailure(err) {
		return "", err
	}
	// A prefer-mode dialer may itself fall back. Count only the actual transport,
	// or an independently established direct connection. A small margin avoids
	// redialing for timer noise.
	if err == nil && trial.desktopReady {
		if trial.direct || trial.path.protocol == other {
			if !base.desktopReady || trial.meetsTarget() || len(trial.samples) == routeSamples && base.cost()-trial.cost() >= max(2, base.cost()/20) {
				return other, nil
			}
		}
		if !base.desktopReady && trial.path.protocol == base.path.protocol && trial.path.relay == base.path.relay {
			return base.path.protocol, nil
		}
	}
	if !base.desktopReady {
		return "", nil
	}
	return base.path.protocol, nil
}

func (l *link) choosePeerRoute(id, expectedKey string, recovering bool, backup *adapterRecovery) error {
	available := desktopAdapters()
	candidates := desktopEgresses(available, backup.best(time.Now(), available))
	if len(candidates) == 1 && l.egress == "" && l.configuredRelay != "" {
		return nil
	}
	budget, stop := context.WithTimeout(l.ctx, 27*time.Second)
	defer stop()
	measure := func(ctx context.Context, name, preference string) (routeReading, error) {
		if err := l.useEgress(ctx, name, preference); err != nil {
			return routeReading{}, err
		}
		b, err := l.verifiedRoutePeer(ctx, id, expectedKey)
		if err != nil {
			return routeReading{}, err
		}
		reading := measurePeerRoute(ctx, l.client, b, l.currentPeerPath, true, 900*time.Millisecond)
		return checkDesktopReading(ctx, l.client, b, l.currentPeerPath, reading), nil
	}
	readings := make(map[string]routeReading)
	observe := func(name string) (routeQuality, error) {
		preference := ""
		if name == l.egress {
			preference = l.relayPreference
		}
		q, err := measure(budget, name, preference)
		readings[name] = q
		return desktopRouteQuality(q, err)
	}
	return selectDesktopEgress(budget, l.egress, candidates, recovering, observe, func(name string) error {
		q := readings[name]
		preference := ""
		if l.configuredRelay == "" {
			// When an earlier adapter won, try to restore the actual measured
			// transport. Keep the live connection if it already won this trial.
			preference = q.path.protocol
			if name == l.egress {
				preference = l.relayPreference
			}
			until, _ := budget.Deadline()
			if time.Until(until) >= 5*time.Second && (recovering || !l.lastRelayTrial.recent(expectedKey, name, q, time.Now())) {
				var otherReading routeReading
				mode, err := compareRelay(q, func(other string) (routeReading, error) {
					trial, cancel := context.WithTimeout(budget, 7*time.Second)
					defer cancel()
					r, e := measure(trial, name, other)
					otherReading = r
					return r, e
				})
				if err != nil {
					return err
				}
				if mode != "" {
					preference = mode
					winning := q
					if mode != q.path.protocol {
						winning = otherReading
					} else if otherReading.desktopReady && otherReading.path.protocol == mode && otherReading.path.relay == q.path.relay &&
						(!q.desktopReady || len(otherReading.samples) == routeSamples && otherReading.cost() <= q.cost()+max(2, q.cost()/20)) {
						// The alternative already fell back to the winning live path.
						// Reopening the same transport again would delay the first frame.
						preference = l.relayPreference
						winning = otherReading
					}
					l.lastRelayTrial = relayTrial{expectedKey, name, winning.path.protocol, winning.path.relay, winning.cost(), time.Now()}
				}
			}
		}
		// The comparison budget does not consume the time needed to restore the
		// best path. The application's cancellation still applies throughout.
		if err := l.useEgress(l.ctx, name, preference); err != nil {
			if transientDesktopRouteFailure(err) && preference != "" {
				err = l.useEgress(l.ctx, name, "")
			}
			if transientDesktopRouteFailure(err) && name != "" {
				err = l.useEgress(l.ctx, "", "")
			}
			if errors.Is(err, errRouteUnavailable) {
				return errTemporarilyUnavailable
			}
			return err
		}
		_, err := l.verifiedRoutePeer(l.ctx, id, expectedKey)
		return err
	})
}
