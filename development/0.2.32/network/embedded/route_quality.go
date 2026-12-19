package main

import (
	"slices"
	"time"
)

const routeSamples = 3
const desktopTargetRTT = 4

type routeQuality struct {
	samples []int
	direct  bool
}

// Prefer repeatable RTTs to a single lucky response. A small tie-breaker
// favors direct connections when the two paths otherwise feel the same.
func (q routeQuality) cost() int {
	if len(q.samples) == 0 {
		return 1 << 30
	}
	ordered := slices.Clone(q.samples)
	slices.Sort(ordered)
	cost := ordered[len(ordered)/2] + (ordered[len(ordered)-1]-ordered[0])/2 + (routeSamples-len(ordered))*100
	if !q.direct {
		cost++
	}
	return cost
}

func (q routeQuality) meetsTarget() bool {
	return len(q.samples) == routeSamples && slices.Min(q.samples) > 0 && slices.Max(q.samples) <= desktopTargetRTT
}

func (q routeQuality) targetRank() int {
	if !q.meetsTarget() {
		return 0
	}
	if q.direct {
		return 2
	}
	return 1
}

// Round up so a measured 4.1 ms never qualifies as 4 ms.
func roundTripMillis(elapsed time.Duration) int {
	return max(1, int((elapsed+time.Millisecond-1)/time.Millisecond))
}

type routeReading struct {
	routeQuality
	path                peerPath
	known, desktopReady bool
}
