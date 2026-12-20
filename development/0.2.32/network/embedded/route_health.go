package main

import (
	"context"
	"slices"
	"time"
)

const (
	liveRecoveryCheck  = 24 * time.Second
	liveDirectFollowup = 10 * time.Second
	livePartialRecheck = 6 * time.Second
	liveHealthWindow   = 10 * time.Second // five player samples
	liveStablePeriod   = 2 * time.Minute
	liveMaxBackoff     = 5 * time.Minute
	liveMinGainMs      = 4
	liveSevereRTT      = 90
)

// One history per open desktop. A missing RTT is separate from a valid zero.
// Samples arrive through the local authenticated viewer's process pipe.
type liveRouteHealth struct {
	history                       []int
	last, nextReview, nextExplore time.Time
	lastStandbyConfirmation       time.Time
	directSince                   time.Time
	backoff, directRetry          time.Duration
	followUpSlowDirect            bool
	confirmOutageProbe            bool
	observedSlowStandby           bool
	reviewSlowDirectEarly         bool
	pathKnown, pathDirect         bool
}

type liveReview struct {
	threshold     int
	explore       bool
	compareDirect bool
	severeDelay   bool
	playerRTT     int
}

type streamRouteReview struct {
	request liveReview
	result  <-chan string
	cancel  context.CancelFunc
}

func (r *streamRouteReview) start(parent context.Context, request liveReview,
	review func(context.Context, time.Duration) string) {
	timeout, dialTimeout := routeReviewTiming(request.playerRTT)
	ctx, cancel := context.WithTimeout(parent, timeout)
	result := make(chan string, 1)
	*r = streamRouteReview{request: request, result: result, cancel: cancel}
	go func() {
		defer cancel()
		result <- review(ctx, dialTimeout)
	}()
}

// Wait for the trial to unwind without blocking the rest of the route loop.
func (r *streamRouteReview) poll(keepRunning bool) (liveReview, string, bool) {
	select {
	case outcome := <-r.result:
		request := r.request
		*r = streamRouteReview{}
		return request, outcome, true
	default:
		if !keepRunning && r.cancel != nil {
			r.cancel()
		}
		return liveReview{}, "", false
	}
}

func (h *liveRouteHealth) observePath(now time.Time, direct bool) {
	if h.pathKnown {
		if h.pathDirect == direct {
			return
		}
		// The tunnel can change paths on its own while the player keeps running.
		// Apply the same recovery schedule as for an explicit path change.
		if direct {
			h.reviewed(now, liveReview{}, "direct")
		} else {
			h.recoveredFromOutage(now, "relay")
		}
		return
	}
	h.pathKnown, h.pathDirect = true, direct
	h.reviewSlowDirectEarly = direct
	if !direct && h.nextExplore.IsZero() {
		h.nextExplore = now.Add(liveHealthWindow)
	}
}

func (h *liveRouteHealth) recoveredFromOutage(now time.Time, route string) {
	h.reviewed(now, liveReview{}, route)
	// Once media is back, give a previously stable direct path one early review.
	// A direct path that failed soon after a prior recovery keeps its backoff.
	if route == "relay" && h.followUpSlowDirect {
		h.nextExplore = now.Add(liveDirectFollowup)
		h.confirmOutageProbe = true
		h.followUpSlowDirect = false
	}
}

// The standby handshake travels over the current route before it can measure
// the alternative. A congested relay needs time for several control exchanges.
func routeReviewTiming(playerRTT int) (reviewTimeout, dialTimeout time.Duration) {
	if playerRTT < 600 {
		return 4 * time.Second, desktopRouteDialTimeout
	}
	delay := time.Duration(min(playerRTT, 2500)) * time.Millisecond
	return 4*time.Second + 6*delay, desktopRouteDialTimeout + delay
}

func (h *liveRouteHealth) observe(now time.Time, rtt int) (liveReview, bool) {
	if rtt < -1 || rtt > 60000 || (!h.last.IsZero() && now.Sub(h.last) < 1500*time.Millisecond) {
		return liveReview{}, false
	}
	if h.last.IsZero() || now.Sub(h.last) > 8*time.Second {
		h.history = nil
		if h.nextExplore.IsZero() {
			h.nextExplore = now.Add(liveRecoveryCheck)
		}
	}
	h.last = now
	if len(h.history) == 36 {
		h.history = h.history[1:]
	}
	h.history = append(h.history, rtt)
	if len(h.history) < 5 {
		return liveReview{}, false
	}
	// Compare the current five samples with the earlier lower quartile. A new
	// stream with no baseline can still react to persistent, serious delay.
	tail := len(h.history) - 5
	earlier := make([]int, 0, tail)
	withinTarget := 0
	for _, v := range h.history[:tail] {
		if v >= 0 {
			earlier = append(earlier, v)
			if v <= desktopTargetRTT {
				withinTarget++
			}
		}
	}
	threshold := liveSevereRTT
	if len(earlier) >= 3 {
		slices.Sort(earlier)
		base := earlier[len(earlier)/4]
		threshold = min(threshold, max(14, base+8, base+base/2))
	}
	bad, spikes, aboveTarget, severe := 0, 0, 0, 0
	for _, v := range h.history[tail:] {
		if v >= liveSevereRTT {
			severe++
		}
		if v > desktopTargetRTT {
			aboveTarget++
		}
		if v < 0 || v >= threshold {
			bad++
		}
		if v < 0 || v >= threshold+20 {
			spikes++
		}
	}
	severeDelay := severe >= 3 && rtt >= liveSevereRTT
	// An oscillating link can miss the target on most samples without ever
	// reaching the congestion threshold. Recheck while the delay is present.
	sustainedDelay := aboveTarget >= 3 && rtt > desktopTargetRTT
	standbyDue := h.observedSlowStandby && !now.Before(h.nextExplore) && sustainedDelay
	urgent := !standbyDue && !now.Before(h.nextReview) && (rtt < 0 || rtt >= threshold) && (bad >= 4 || spikes >= 3)
	// A previously fast direct path can exceed the target long before the
	// general congestion threshold. Check its standby once while keeping media up.
	early := h.reviewSlowDirectEarly && withinTarget >= 5 && sustainedDelay && !now.Before(h.nextReview)
	// A path can be consistently slow from the first frame. In that case
	// the rolling baseline alone never asks whether the standby is faster.
	if !urgent && !early && now.Before(h.nextExplore) {
		return liveReview{}, false
	}
	req := liveReview{threshold: threshold, severeDelay: severeDelay}
	if !urgent {
		// An adapter trial can defer this request. Advance the clock only after a result.
		req.threshold = desktopTargetRTT + 1
		req.explore = true
		req.compareDirect = sustainedDelay
	}
	if severeDelay || sustainedDelay {
		recent := slices.Clone(h.history[tail:])
		slices.Sort(recent)
		req.playerRTT = recent[len(recent)/2]
	}
	return req, true
}

func (h *liveRouteHealth) reviewed(now time.Time, request liveReview, outcome string) {
	h.reviewSlowDirectEarly = false
	confirmMiss := h.confirmOutageProbe && request.explore && outcome == "standby-unavailable"
	if request.explore || outcome == "direct" || outcome == "relay" {
		h.confirmOutageProbe = false
	}
	// Give a recently lost direct path or a partially responsive spare one
	// complete new sample group while leaving media on the working path.
	// Never bypass the settling period of a flapping route.
	if (outcome == "standby-partial" || confirmMiss) && h.directRetry <= liveRecoveryCheck && h.backoff <= time.Minute &&
		(h.lastStandbyConfirmation.IsZero() || now.Sub(h.lastStandbyConfirmation) >= liveStablePeriod) {
		h.lastStandbyConfirmation = now
		h.observedSlowStandby = false
		h.followUpSlowDirect = false
		h.nextExplore = now.Add(livePartialRecheck)
		h.nextReview = h.nextExplore
		return
	}
	// Three complete out-of-band round trips prove that the spare is still
	// usable. It is cheap to watch a draining queue without moving the player.
	// A recently flapping link or an unanswered sample retains its backoff.
	if outcome == "standby-slow" && h.directRetry <= liveRecoveryCheck {
		delay := liveDirectFollowup
		if h.observedSlowStandby && !request.severeDelay {
			delay = liveRecoveryCheck
		}
		h.observedSlowStandby = true
		h.followUpSlowDirect = false
		h.nextExplore = now.Add(delay)
		h.nextReview = h.nextExplore
		return
	}
	h.observedSlowStandby = false
	// A full set of similar standby replies is evidence of reachability.
	// While video still misses its target, remeasure off-path without
	// treating a tie as an outage or moving the stream. Keep flap backoff.
	if outcome == "standby-similar" && request.playerRTT > desktopTargetRTT &&
		h.directRetry <= liveRecoveryCheck && h.backoff <= time.Minute {
		h.followUpSlowDirect = false
		h.nextExplore = now.Add(liveRecoveryCheck)
		h.nextReview = now.Add(liveHealthWindow)
		return
	}
	switch outcome {
	case "healthy":
		h.reviewSlowDirectEarly = h.pathKnown && h.pathDirect
		h.nextExplore = now.Add(liveStablePeriod)
	case "direct", "relay":
		h.pathKnown, h.pathDirect = true, outcome == "direct"
		h.history = nil
		h.backoff = 0
		h.followUpSlowDirect = false
		h.nextReview = now.Add(liveHealthWindow)
		if outcome == "direct" {
			h.reviewSlowDirectEarly = true
			h.directSince = now
			// A successful handover has no media baseline yet. Reuse the
			// startup window. Healthy direct video only needs a local check.
			h.nextExplore = now.Add(liveRecoveryCheck)
			return
		}
		// A recently recovered direct path that immediately deteriorates again
		// deserves a longer settling period. A stable direct path starts fresh.
		if !h.directSince.IsZero() && now.Sub(h.directSince) < liveStablePeriod {
			h.directRetry = min(liveMaxBackoff, 2*max(liveRecoveryCheck, h.directRetry))
		} else {
			h.directRetry = liveRecoveryCheck
			h.followUpSlowDirect = true
		}
		h.directSince = time.Time{}
		h.nextExplore = now.Add(h.directRetry)
	default:
		if request.explore {
			// A formerly active direct path still answering all three probes may
			// just be draining its queue. Check it once more before backing off.
			if (outcome == "slow-direct-restored" || outcome == "standby-slow") && h.followUpSlowDirect {
				h.nextExplore = now.Add(liveDirectFollowup)
			} else {
				h.directRetry = min(liveMaxBackoff, 2*max(liveRecoveryCheck, h.directRetry))
				h.nextExplore = now.Add(h.directRetry)
			}
			h.followUpSlowDirect = false
			// Failure of the standby route should not suppress a new problem on
			// the route that is actually carrying the desktop.
			if settle := now.Add(liveHealthWindow); h.nextReview.Before(settle) {
				h.nextReview = settle
			}
			return
		}
		h.backoff = min(liveMaxBackoff, max(time.Minute, 2*h.backoff))
		h.nextReview = now.Add(h.backoff)
		if settle := now.Add(liveRecoveryCheck); h.nextExplore.Before(settle) {
			h.nextExplore = settle
		}
	}
}

// Both measurements go to the same authenticated desktop over its existing
// tunnel. The live sockets, viewer, codec, and other devices stay in place.
func reviewLiveRoute(ctx context.Context, request liveReview, measure func() routeReading,
	standby func(bool) ([]int, bool), begin func(bool) (func(bool) bool, bool), authorized func() bool) string {
	if ctx.Err() != nil || !authorized() {
		return "unavailable"
	}
	current := measure()
	if ctx.Err() != nil || !authorized() || !current.known {
		return "unavailable"
	}
	if request.explore && current.direct && !request.compareDirect {
		return "healthy"
	}
	threshold := request.threshold
	if request.explore && current.direct {
		threshold = desktopTargetRTT + liveMinGainMs
	}
	// Small probes can slip between video packets while the player's control
	// packets queue. Use the same session's sustained media RTT in that case.
	currentCost := current.cost()
	playerShowsDelay := len(current.samples) == routeSamples && request.playerRTT > desktopTargetRTT
	if playerShowsDelay {
		currentCost = max(currentCost, request.playerRTT)
	}
	requirePreview := false
	if len(current.samples) == routeSamples {
		sorted := slices.Clone(current.samples)
		slices.Sort(sorted)
		if sorted[1] < threshold && sorted[2]-sorted[0] < max(10, threshold/2) {
			if !playerShowsDelay && (current.direct || !request.explore) {
				return "keep"
			}
			// A fast relay should still look for direct connectivity during its
			// scheduled check, but never move media to an unmeasured standby.
			requirePreview = !request.explore || !playerShowsDelay
		}
	}
	improvement := max(liveMinGainMs, (currentCost+4)/5)
	currentRank := current.targetRank()
	if playerShowsDelay {
		currentRank = 0
	}
	accept := func(alternate routeQuality) bool {
		if rank := alternate.targetRank(); rank != currentRank {
			return rank > currentRank
		}
		return currentCost-alternate.cost() >= improvement
	}
	previewed := false
	if standby != nil {
		samples, supported := standby(!current.direct)
		if ctx.Err() != nil || !authorized() {
			return "unavailable"
		}
		if supported {
			if len(samples) != routeSamples {
				if len(samples) > 0 && len(samples) < routeSamples {
					return "standby-partial"
				}
				return "standby-unavailable"
			}
			spare := routeQuality{direct: !current.direct, samples: samples}
			if !accept(spare) {
				spareCost := spare.cost()
				if len(current.samples) == routeSamples && currentCost >= desktopTargetRTT+liveMinGainMs && spareCost-currentCost >= improvement {
					return "standby-slow"
				}
				return "standby-similar"
			}
			previewed = true
		}
	}
	if requirePreview && !previewed {
		return "keep"
	}
	finish, available := begin(current.direct)
	if !available {
		return "no-alternative"
	}
	trial := measure()
	comparable := ctx.Err() == nil && authorized() && trial.known && trial.direct != current.direct &&
		len(trial.samples) == routeSamples
	gain := currentCost - trial.cost()
	keep := comparable && accept(trial.routeQuality)
	if !finish(keep) {
		return "superseded"
	}
	if !keep {
		if comparable && !current.direct && len(current.samples) == routeSamples &&
			currentCost >= desktopTargetRTT+liveMinGainMs && -gain >= improvement {
			return "slow-direct-restored"
		}
		return "restored"
	}
	if trial.direct {
		return "direct"
	}
	return "relay"
}
