package main

import (
	"context"
	"time"
)

type streamRouteStatus struct {
	path              peerPath
	known             bool
	rtt               int
	pending           <-chan int
	nextProbe         time.Time
	acceptPlayerAfter time.Time
}

const streamPlayerSettle = 5 * time.Second

func (s *streamRouteStatus) label() string {
	if !s.known {
		return ""
	}
	if s.path.direct {
		return "direct"
	}
	return "relay"
}

func (s *streamRouteStatus) identify(path peerPath, known bool, now time.Time) bool {
	if known == s.known && (!known || path == s.path) {
		return false
	}
	// A pending reply belongs to its original route, even if the label is unchanged.
	*s = streamRouteStatus{path: path, known: known, acceptPlayerAfter: now.Add(streamPlayerSettle)}
	return true
}

func (s *streamRouteStatus) selectionRTT(path peerPath, known bool, player int, now time.Time) int {
	if !known || !s.known || path != s.path {
		return -1
	}
	if !now.Before(s.acceptPlayerAfter) {
		return player
	}
	if s.rtt > 0 {
		return s.rtt
	}
	return -1
}

func (s *streamRouteStatus) measure(now time.Time, start func() <-chan int) bool {
	if !s.known {
		return false
	}
	completed := false
	select {
	case s.rtt = <-s.pending:
		s.pending = nil
		completed = true
	default:
	}
	if s.pending == nil && !now.Before(s.nextProbe) {
		s.pending = start()
		s.nextProbe = now.Add(6 * time.Second)
	}
	return completed
}

func (s controllerSession) identifyRoute(path peerPath, known bool, now time.Time) bool {
	if !s.route.identify(path, known, now) {
		return false
	}
	// Discard samples from the previous path without forgetting a relay's backoff.
	s.health.history = nil
	if known {
		s.health.observePath(now, path.direct)
	}
	return true
}

func (l *link) reportStreamRoute(id string, session controllerSession, path peerPath, known bool, now time.Time) {
	status := session.route
	changed := session.identifyRoute(path, known, now)
	network := l.client
	measured := status.measure(now, func() <-chan int {
		result := make(chan int, 1)
		go func() {
			ctx, cancel := context.WithTimeout(session.forwarder.ctx, 400*time.Millisecond)
			defer cancel()
			if before, ok := observedPeerPath(network, session.peer); !ok || before != path {
				result <- 0
				return
			}
			rtt := echoRTT(ctx, network, session.peer.ip)
			if after, ok := observedPeerPath(network, session.peer); !ok || after != path {
				rtt = 0
			}
			result <- rtt
		}()
		return result
	})
	if changed || measured {
		l.emit(response{Kind: "streamRoute", ID: id, Route: status.label(), RouteRTT: status.rtt})
	}
}

func (l *link) observeStreamHealth(id string, rtt int) {
	session, ok := l.viewers[id]
	if !ok || session.health == nil || session.routeReview == nil || l.client == nil {
		return
	}
	network := l.client
	bound := session.peer
	videoWithin := func(maxAge time.Duration) bool {
		last := session.forwarder.lastVideo.Load()
		return last > 0 && time.Since(desktopStreamClock)-time.Duration(last) < maxAge
	}
	videoRecent := func() bool { return videoWithin(450 * time.Millisecond) }
	sessionValid := func() bool {
		if session.forwarder.ctx.Err() != nil {
			return false
		}
		l.mu.RLock()
		current, exists := l.bindings[id]
		valid := exists && current == bound && bound.alias.IsValid() && time.Now().Before(l.validUntil)
		l.mu.RUnlock()
		if !valid {
			return false
		}
		key, _, ok := network.IdentityForIP(bound.ip)
		return ok && key == bound.key
	}
	// Serialize trials for this desktop while letting the account loop service
	// other sessions and renewals during a slow peer's standby negotiation.
	review := session.routeReview
	if review.result != nil {
		allowed := sessionValid()
		request, outcome, done := review.poll(videoRecent() && allowed)
		if !done {
			if path, known := l.currentPeerPath(bound); !known || path != session.route.path || !videoWithin(3*time.Second) || !allowed {
				l.reportStreamRoute(id, session, peerPath{}, false, time.Now())
			}
			return
		}
		if sessionValid() {
			session.health.reviewed(time.Now(), request, outcome)
			if outcome == "slow-direct-restored" {
				outcome = "restored"
			}
			if outcome != "healthy" {
				l.emit(response{Kind: "liveRoute", ID: id, Code: outcome})
			}
		}
	}
	now := time.Now()
	path, known := l.currentPeerPath(bound)
	adapterRTT := session.route.selectionRTT(path, known && videoWithin(3*time.Second), rtt, now)
	checkingAdapter := session.adapters.observe(session.forwarder.ctx, network, bound, l.egress, adapterRTT, videoRecent, sessionValid)
	changed, recovering := session.pathRecovery.observe(session.forwarder.ctx, network, bound, func() (bool, bool) {
		p, ok := l.currentPeerPath(bound)
		return p.direct, ok
	}, videoRecent, sessionValid, session.adapters.hasCandidate)
	if changed != "" {
		session.health.recoveredFromOutage(time.Now(), changed)
		l.emit(response{Kind: "liveRoute", ID: id, Code: changed})
		path, known = l.currentPeerPath(bound)
	}
	stable := known && !checkingAdapter && !recovering && videoWithin(3*time.Second) && sessionValid()
	l.reportStreamRoute(id, session, path, stable, now)
	if !stable {
		return
	}
	rtt = session.route.selectionRTT(path, stable, rtt, now)
	if rtt < 0 && now.Before(session.route.acceptPlayerAfter) {
		return
	}
	req, needed := session.health.observe(now, rtt)
	if !needed {
		return
	}
	if req.explore && !req.compareDirect && path.direct {
		// A healthy direct desktop only needs a local route-status lookup.
		// No probes or trial switch are needed to rediscover its own path.
		session.health.reviewed(time.Now(), req, "healthy")
		return
	}
	limit := time.Duration(max(180, min(550, 2*rtt+75))) * time.Millisecond
	review.start(session.forwarder.ctx, req, func(ctx context.Context, dialTimeout time.Duration) string {
		probeTimeout := limit + dialTimeout - desktopRouteDialTimeout
		path := func(b binding) (peerPath, bool) {
			if !sessionValid() {
				return peerPath{}, false
			}
			return observedPeerPath(network, b)
		}
		return reviewLiveRoute(ctx, req, func() routeReading {
			return measurePeerRoute(ctx, network, bound, path, false, probeTimeout)
		}, func(direct bool) ([]int, bool) {
			return measureStandbyPath(ctx, network, bound, direct, limit, dialTimeout, sessionValid)
		}, func(direct bool) (func(bool) bool, bool) {
			return beginPairedPathTrial(ctx, network, bound, direct, dialTimeout)
		}, sessionValid)
	})
}
