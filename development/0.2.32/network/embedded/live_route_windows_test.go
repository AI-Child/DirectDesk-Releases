package main

import (
	"context"
	"testing"
	"time"
)

func TestSlowStreamReviewUsesBackgroundAndStopsWithSession(t *testing.T) {
	session, disconnect := context.WithCancel(t.Context())
	defer disconnect()
	var review streamRouteReview
	dialBudget := make(chan time.Duration, 1)
	review.start(session, liveReview{playerRTT: 1160}, func(ctx context.Context, dialTimeout time.Duration) string {
		dialBudget <- dialTimeout
		<-ctx.Done()
		return "unavailable"
	})
	select {
	case got := <-dialBudget:
		if want := 1960 * time.Millisecond; got != want {
			t.Fatalf("slow route dial window %v, want %v", got, want)
		}
	case <-time.After(time.Second):
		t.Fatal("review did not start in background")
	}
	select {
	case <-review.result:
		t.Fatal("review ended without a session stop")
	default:
	}
	disconnect()
	select {
	case outcome := <-review.result:
		if outcome != "unavailable" {
			t.Fatalf("cancelled review outcome %q", outcome)
		}
	case <-time.After(time.Second):
		t.Fatal("review outlived the streaming session")
	}
}

func TestStreamRouteMeasurementDiscardsPreviousPath(t *testing.T) {
	var status streamRouteStatus
	now := time.Unix(420, 0)
	first := peerPath{relay: "relay", protocol: "quic"}
	second := peerPath{relay: "relay", protocol: "ws"}
	if !status.identify(first, true, now) || status.label() != "relay" {
		t.Fatal("first relay was not identified")
	}
	oldResult := make(chan int, 1)
	status.measure(now, func() <-chan int { return oldResult })
	oldResult <- 8
	if !status.measure(now.Add(time.Second), func() <-chan int { t.Fatal("probe restarted too early"); return nil }) || status.rtt != 8 {
		t.Fatal("first relay measurement was not accepted")
	}
	status.measure(now.Add(6*time.Second), func() <-chan int { return oldResult })
	if !status.identify(second, true, now.Add(6*time.Second)) || status.rtt != 0 || status.label() != "relay" {
		t.Fatal("a transport change retained a stale RTT")
	}
	oldResult <- 9
	newResult := make(chan int, 1)
	if status.measure(now.Add(7*time.Second), func() <-chan int { return newResult }) || status.rtt != 0 {
		t.Fatal("a late response from the first relay was accepted")
	}
	newResult <- 27
	if !status.measure(now.Add(8*time.Second), func() <-chan int { t.Fatal("probe restarted too early"); return nil }) || status.rtt != 27 {
		t.Fatal("the new relay measurement was not accepted")
	}
	if !status.identify(peerPath{}, false, now.Add(9*time.Second)) || status.rtt != 0 || status.label() != "" {
		t.Fatal("loss of the verified route retained a stale measurement")
	}
}

func TestStreamSelectionRTTSettlesAfterHandover(t *testing.T) {
	start := time.Unix(420, 0)
	relay := peerPath{relay: "relay", protocol: "quic"}
	direct := peerPath{direct: true, remoteEndpoint: "desktop"}
	status := streamRouteStatus{path: relay, known: true, rtt: 210}
	if got := status.selectionRTT(relay, true, 320, start); got != 320 {
		t.Fatalf("active route discarded its player sample: %d", got)
	}
	if got := status.selectionRTT(direct, true, 320, start); got != -1 {
		t.Fatalf("old player sample crossed a route change before commit: %d", got)
	}
	status.identify(direct, true, start)
	if got := status.selectionRTT(direct, true, 320, start); got != -1 {
		t.Fatalf("old player sample used with no probe: %d", got)
	}
	status.rtt = 12
	if got := status.selectionRTT(direct, true, 320, start.Add(4*time.Second)); got != 12 {
		t.Fatalf("new route probing did not replace the old player sample: %d", got)
	}
	if got := status.selectionRTT(direct, true, 15, start.Add(streamPlayerSettle)); got != 15 {
		t.Fatalf("stable route did not accept a player sample: %d", got)
	}
	status.identify(peerPath{}, false, start.Add(6*time.Second))
	status.identify(direct, true, start.Add(8*time.Second))
	if got := status.selectionRTT(direct, true, 15, start.Add(8*time.Second)); got != -1 {
		t.Fatalf("same endpoint after loss reused its old player sample: %d", got)
	}
}

func TestLiveRouteHistory(t *testing.T) {
	base := time.Unix(420, 0)
	for _, tc := range []struct {
		name    string
		samples []int
		want    bool
	}{
		{"one spike", []int{4, 4, 4, 4, 4, 4, 65, 4, 4, 4}, false},
		{"four elevated after good baseline", []int{4, 4, 4, 4, 4, 4, 15, 15, 15, 15}, true},
		{"stable moderate latency", []int{35, 34, 36, 35, 34, 36, 35, 35, 35, 35}, false},
		{"intermittent severe jitter", []int{5, 5, 5, 5, 40, 5, 41, 5, 40}, true},
		{"stable four ms", []int{4, 4, 4, 4, 4, 4, 4, 4}, false},
		{"persistent missing data", []int{-1, -1, -1, -1, -1}, true},
		{"already very slow when opened", []int{107, 102, 104, 106, 101}, true},
		{"recovered by latest sample", []int{4, 4, 4, 4, 60, 60, 60, 60, 4}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var h liveRouteHealth
			var got bool
			for i, x := range tc.samples {
				_, got = h.observe(base.Add(time.Duration(2*i)*time.Second), x)
			}
			if got != tc.want {
				t.Fatalf("review %t, want %t", got, tc.want)
			}
		})
	}
	var h liveRouteHealth
	for i := 0; i < 8; i++ {
		h.observe(base.Add(time.Duration(2*i)*time.Second), 4)
	}
	end := h.last
	for _, x := range []int{-2, 60001, 500, 500} {
		h.observe(end, x)
	}
	if len(h.history) != 8 || h.last != end {
		t.Fatal("duplicate or invalid samples entered history")
	}
	if _, ok := h.observe(end.Add(12*time.Second), 150); ok || len(h.history) != 1 {
		t.Fatal("data across a suspended stream was combined")
	}
	now := end.Add(12 * time.Second)
	for _, d := range []time.Duration{1, 2, 4, 5, 5} {
		h.reviewed(now, liveReview{}, "no-alternative")
		if h.nextReview.Sub(now) != d*time.Minute {
			t.Fatal("incorrect retry rate")
		}
		now = h.nextReview
	}
	h.reviewed(now, liveReview{}, "direct")
	if len(h.history) != 0 || h.nextReview.Sub(now) != liveHealthWindow || h.backoff != 0 {
		t.Fatal("new path inherited old history")
	}
	var explored int
	for i := 1; i <= 66; i++ {
		sampleTime := now.Add(time.Duration(2*i) * time.Second)
		req, ok := h.observe(sampleTime, 22)
		if ok && req.explore {
			explored++
			h.reviewed(sampleTime, req, "healthy")
		}
	}
	if explored != 1 {
		t.Fatalf("stable path exploration count %d", explored)
	}
}

func TestLiveRecoverySchedule(t *testing.T) {
	start := time.Unix(1000, 0)
	exploration := liveReview{explore: true}
	t.Run("one early review after a stable direct path goes offline", func(t *testing.T) {
		var h liveRouteHealth
		h.recoveredFromOutage(start, "relay")
		for elapsed := time.Duration(0); elapsed <= liveDirectFollowup; elapsed += 2 * time.Second {
			req, ok := h.observe(start.Add(elapsed), 6)
			if ok != (elapsed == liveDirectFollowup) || (ok && !req.explore) {
				t.Fatalf("after outage at %s: %+v, review=%t", elapsed, req, ok)
			}
		}
		first := h.nextExplore
		h.reviewed(first, exploration, "no-alternative")
		if h.nextExplore.Sub(first) != 2*liveRecoveryCheck {
			t.Fatal("a still unavailable path did not back off after its early review")
		}
		h.reviewed(h.nextExplore, exploration, "direct")
		secondLoss := h.directSince.Add(12 * time.Second)
		h.recoveredFromOutage(secondLoss, "relay")
		if h.nextExplore.Sub(secondLoss) < 2*liveRecoveryCheck {
			t.Fatal("a repeatedly failing direct path bypassed its settling period")
		}
	})
	t.Run("first direct check while stable on relay", func(t *testing.T) {
		for _, openedOnRelay := range []bool{false, true} {
			var h liveRouteHealth
			if !openedOnRelay {
				h.reviewed(start, liveReview{}, "relay")
			}
			for elapsed := time.Duration(0); elapsed <= liveRecoveryCheck; elapsed += 2 * time.Second {
				req, ok := h.observe(start.Add(elapsed), 22)
				if ok != (elapsed == liveRecoveryCheck) || (ok && !req.explore) {
					t.Fatalf("opened on relay %t at %s: %+v %t", openedOnRelay, elapsed, req, ok)
				}
			}
		}
	})
	t.Run("unusable standby backs off and active congestion stays observable", func(t *testing.T) {
		var h liveRouteHealth
		h.reviewed(start, liveReview{}, "relay")
		now := start
		for _, want := range []time.Duration{48 * time.Second, 96 * time.Second, 192 * time.Second, 5 * time.Minute, 5 * time.Minute} {
			now = h.nextExplore
			h.reviewed(now, exploration, "restored")
			if h.nextExplore.Sub(now) != want {
				t.Fatalf("retry after %s, wanted %s", h.nextExplore.Sub(now), want)
			}
		}
		var review liveReview
		var ok bool
		for i, sample := range []int{12, 12, 12, 12, 12, 12, 100, 100, 100, 100} {
			review, ok = h.observe(now.Add(time.Duration(2*i)*time.Second), sample)
		}
		if !ok || review.explore || !h.nextExplore.After(h.last) {
			t.Fatal("a poor standby route suppressed a new degradation on the active relay")
		}
	})
	t.Run("a repeatedly failing direct link waits longer until stable", func(t *testing.T) {
		var h liveRouteHealth
		h.reviewed(start, liveReview{}, "relay")
		now := h.nextExplore
		for _, wait := range []time.Duration{48 * time.Second, 96 * time.Second, 192 * time.Second, 5 * time.Minute} {
			h.reviewed(now, exploration, "direct")
			now = now.Add(18 * time.Second)
			h.reviewed(now, liveReview{}, "relay")
			if h.nextExplore.Sub(now) != wait {
				t.Fatalf("flapping link retried after %s, wanted %s", h.nextExplore.Sub(now), wait)
			}
			now = h.nextExplore
		}
		h.reviewed(now, exploration, "direct")
		now = now.Add(liveStablePeriod + time.Second)
		h.reviewed(now, liveReview{}, "relay")
		if h.nextExplore.Sub(now) != liveRecoveryCheck {
			t.Fatal("a previously stable direct path kept its old penalty")
		}
	})
	t.Run("one earlier check for a reachable but congested former direct path", func(t *testing.T) {
		var h liveRouteHealth
		h.reviewed(start, liveReview{}, "relay")
		first := h.nextExplore
		h.reviewed(first, exploration, "slow-direct-restored")
		if h.nextExplore.Sub(first) != liveDirectFollowup {
			t.Fatal("a responsive standby entered long backoff after its first probe")
		}
		next := h.nextExplore
		h.reviewed(next, exploration, "slow-direct-restored")
		if h.nextExplore.Sub(next) != 2*liveRecoveryCheck {
			t.Fatal("a persistently slow path got more than one early follow-up")
		}
		now := h.nextExplore
		h.reviewed(now, exploration, "direct")
		h.reviewed(now.Add(18*time.Second), liveReview{}, "relay")
		next = h.nextExplore
		h.reviewed(next, exploration, "slow-direct-restored")
		if h.nextExplore.Sub(next) < 2*liveRecoveryCheck {
			t.Fatal("a repeatedly failing direct path bypassed its settling period")
		}
		var startedOnRelay liveRouteHealth
		startedOnRelay.reviewed(start, exploration, "slow-direct-restored")
		if startedOnRelay.nextExplore.Sub(start) != 2*liveRecoveryCheck {
			t.Fatal("a path that never carried the desktop received a fast retry")
		}
	})
}

func TestNewRelayedViewersLookForDirectIndependently(t *testing.T) {
	start := time.Unix(1200, 0)
	first, second := &liveRouteHealth{}, &liveRouteHealth{}
	secondOpenedAt := start.Add(4 * time.Second)
	first.observePath(start, false)
	second.observePath(secondOpenedAt, false)
	for i := 0; i < 8; i++ {
		now := start.Add(time.Duration(i) * 2 * time.Second)
		for _, viewer := range []struct {
			health *liveRouteHealth
			opened time.Time
		}{{first, start}, {second, secondOpenedAt}} {
			if now.Before(viewer.opened) {
				continue
			}
			viewer.health.observePath(now, false) // Repeated route readback does not restart its timer.
			req, check := viewer.health.observe(now, 5)
			want := now == viewer.opened.Add(liveHealthWindow)
			if check != want || (check && !req.explore) {
				t.Fatalf("viewer opened at %v reviewed at %v: %+v, due %v", viewer.opened, now, req, check)
			}
			if check {
				viewer.health.reviewed(now, req, "standby-unavailable")
			}
		}
	}
}

func TestResponsiveStandbyReviewIntervals(t *testing.T) {
	start := time.Unix(1200, 0)
	for _, onRelay := range []bool{false, true} {
		var h liveRouteHealth
		if onRelay {
			h.reviewed(start, liveReview{}, "relay")
		}
		now := start
		for _, wait := range []time.Duration{liveDirectFollowup, liveRecoveryCheck, liveRecoveryCheck} {
			h.reviewed(now, liveReview{explore: onRelay}, "standby-slow")
			if h.nextExplore.Sub(now) != wait || !h.nextExplore.Equal(h.nextReview) {
				t.Fatalf("onRelay %t: checked responsive spare after %v", onRelay, h.nextExplore.Sub(now))
			}
			now = h.nextExplore
		}
		h.reviewed(now, liveReview{explore: true}, "standby-unavailable")
		if h.nextExplore.Sub(now) < 2*liveRecoveryCheck || h.observedSlowStandby {
			t.Fatal("incomplete sample retained quick retry")
		}
		now = h.nextExplore
		h.reviewed(now, liveReview{}, "direct")
		h.reviewed(now.Add(10*time.Second), liveReview{}, "relay")
		now = h.nextExplore
		h.reviewed(now, liveReview{explore: true}, "standby-slow")
		if h.nextExplore.Sub(now) < 2*liveRecoveryCheck {
			t.Fatal("complete probes cancelled backoff after a fast reverse handoff")
		}
	}
}

func TestPartialStandbyRecheck(t *testing.T) {
	start := time.Unix(1250, 0)
	for _, oldRoute := range []string{"direct", "relay"} {
		var h liveRouteHealth
		h.reviewed(start, liveReview{}, oldRoute)
		now := start.Add(30 * time.Second)
		request := liveReview{explore: true}
		h.reviewed(now, request, "standby-partial")
		for i := 0; i <= 5; i++ {
			when := now.Add(time.Duration(2*i-4) * time.Second)
			_, check := h.observe(when, 18)
			if check != (when == now.Add(livePartialRecheck)) {
				t.Fatalf("%s reviewed at %s: %v", oldRoute, when.Sub(now), check)
			}
		}
		again := now.Add(livePartialRecheck)
		h.reviewed(again, request, "standby-partial")
		if h.nextExplore.Sub(again) < 2*liveRecoveryCheck {
			t.Fatal("repeated partial results bypassed normal backoff")
		}
	}
	for _, result := range []string{"standby-unavailable", "no-alternative"} {
		var h liveRouteHealth
		h.reviewed(start, liveReview{explore: true}, result)
		if h.nextExplore.Sub(start) < 2*liveRecoveryCheck {
			t.Fatalf("no confirmed response got an early retry: %s", result)
		}
	}
	for _, h := range []liveRouteHealth{{directRetry: 2 * liveRecoveryCheck}, {backoff: 2 * time.Minute}} {
		h.reviewed(start, liveReview{explore: true}, "standby-partial")
		if h.nextExplore.Sub(start) <= livePartialRecheck {
			t.Fatal("a flapping route received a fast retry")
		}
	}
}

func TestSustainedSevereDelayKeepsWatchingReachableStandby(t *testing.T) {
	now := time.Unix(1300, 0)
	var h liveRouteHealth
	for i := 0; i < 6; i++ {
		h.observe(now, 4)
		now = now.Add(2 * time.Second)
	}
	for _, value := range []int{145, 4, 4, 4, 4} {
		req, _ := h.observe(now, value)
		if req.severeDelay {
			t.Fatal("one spike entered fast monitoring")
		}
		now = now.Add(2 * time.Second)
	}
	var req liveReview
	for i := 0; i < 5; i++ {
		req, _ = h.observe(now, 140)
		now = now.Add(2 * time.Second)
	}
	if !req.severeDelay {
		t.Fatal("repeated severe media delay was missed")
	}
	for i := 0; i < 3; i++ {
		h.reviewed(now, req, "standby-slow")
		if h.nextExplore.Sub(now) != liveDirectFollowup {
			t.Fatal("waited too long on a severely congested active route")
		}
		now = h.nextExplore
	}
	h.reviewed(now, liveReview{}, "standby-slow")
	if h.nextExplore.Sub(now) != liveRecoveryCheck {
		t.Fatal("failed to reduce probing once media delay settled")
	}
}

// An interface trial or path recovery can outlast the scheduled health review.
func TestPeriodicReviewWaitsForAvailableRoute(t *testing.T) {
	start := time.Unix(4000, 0)
	for _, rtt := range []int{4, 35} {
		var h liveRouteHealth
		firstDue := start.Add(liveRecoveryCheck)
		for tick := 0; tick <= 16; tick++ {
			now := start.Add(time.Duration(tick) * 2 * time.Second)
			req, due := h.observe(now, rtt)
			if now.Before(firstDue) {
				if due {
					t.Fatal("checked a stable route too early")
				}
				continue
			}
			if !due || !req.explore {
				t.Fatalf("scheduled check lost at %v, RTT %d", now.Sub(start), rtt)
			}
			if tick < 16 {
				continue
			} // other work still owns the route; no outcome yet
			if req.compareDirect != (rtt == 35) {
				t.Fatal("lost the active window's samples while deferred")
			}
			h.reviewed(now, req, "healthy")
			if _, due := h.observe(now.Add(2*time.Second), rtt); due || h.nextExplore != now.Add(liveStablePeriod) {
				t.Fatal("completed check ran again before its next interval")
			}
		}
	}
}

func TestPeriodicCheckOfConsistentlySlowDirect(t *testing.T) {
	start := time.Unix(2000, 0)
	for _, tc := range []struct {
		name    string
		tail    []int
		compare bool
	}{
		{"above target since first frame", []int{16, 15, 17, 16, 15}, true},
		{"already at target", []int{4, 4, 4, 4, 4}, false},
		{"sustained just above 4 ms", []int{5, 5, 5, 5, 5}, true},
		{"one spike", []int{4, 4, 4, 4, 16}, false},
		{"recovered before comparison", []int{16, 16, 16, 16, 4}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var h liveRouteHealth
			var req liveReview
			var ok bool
			for i := 0; i <= 12; i++ {
				sample := tc.tail[0]
				if i >= 8 {
					sample = tc.tail[i-8]
				}
				req, ok = h.observe(start.Add(time.Duration(i)*2*time.Second), sample)
				if ok && i < 12 {
					t.Fatal("premature trial on steady or briefly spiking link")
				}
			}
			if !ok || !req.explore || req.compareDirect != tc.compare {
				t.Fatalf("unexpected first scheduled comparison: %+v", req)
			}
			if (tc.compare && req.playerRTT != tc.tail[0]) || (!tc.compare && req.playerRTT != 0) {
				t.Fatalf("unexpected sustained player RTT: %d", req.playerRTT)
			}
		})
	}
}

func TestFirstReviewOfSeverelyCongestedRelay(t *testing.T) {
	var health liveRouteHealth
	start := time.Unix(3000, 0)
	var request liveReview
	var due bool
	// Values observed on the home-to-office stream, fed at the viewer's
	// regular reporting interval. Tiny control probes still look healthy.
	for i, rtt := range []int{8102, 7062, 3858, 6764, 9418} {
		request, due = health.observe(start.Add(time.Duration(i)*2*time.Second), rtt)
	}
	if !due || request.explore || !request.severeDelay || request.playerRTT != 7062 {
		t.Fatalf("first urgent review missing: %+v", request)
	}
	for _, tc := range []struct {
		name      string
		standby   []int
		supported bool
		want      string
	}{
		{"confirmed faster direct", []int{2, 3, 2}, true, "direct"},
		{"partial direct replies", []int{2, 3}, true, "standby-partial"},
		{"unreachable direct", nil, true, "standby-unavailable"},
		{"standby just as congested", []int{7000, 7010, 7040}, true, "standby-similar"},
		{"older peer with no standby preview", nil, false, "keep"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			onDirect, tried := false, false
			result := reviewLiveRoute(t.Context(), request, func() routeReading {
				return routeReading{routeQuality: routeQuality{direct: onDirect, samples: []int{2, 2, 2}}, known: true}
			}, func(direct bool) ([]int, bool) {
				if !direct || onDirect {
					t.Fatal("expected to measure the direct standby with media still on relay")
				}
				return tc.standby, tc.supported
			}, func(fromDirect bool) (func(bool) bool, bool) {
				if fromDirect || tried {
					t.Fatal("invalid trial")
				}
				tried, onDirect = true, true
				return func(keep bool) bool { onDirect = keep; return true }, true
			}, func() bool { return true })
			if result != tc.want || tried != (tc.want == "direct") || onDirect != tried {
				t.Fatalf("result %s, tried direct %t, on direct %t", result, tried, onDirect)
			}
		})
	}
}

func TestLiveRouteTrialCommitAndRollback(t *testing.T) {
	reading := func(direct bool, ms ...int) routeReading {
		return routeReading{routeQuality: routeQuality{samples: ms, direct: direct}, known: true}
	}
	for _, tc := range []struct {
		name           string
		old, next      routeReading
		req            liveReview
		outcome        string
		finished, keep bool
	}{
		{"faster relay", reading(true, 37, 39, 42), reading(false, 10, 9, 11), liveReview{threshold: 14}, "relay", true, true},
		{"return to direct", reading(false, 17, 16, 19), reading(true, 3, 4, 4), liveReview{threshold: 5, explore: true}, "direct", true, true},
		{"slower alternate", reading(true, 19, 21, 22), reading(false, 40, 43, 44), liveReview{threshold: 14}, "restored", true, false},
		{"reachable slow former direct", reading(false, 16, 18, 20), reading(true, 139, 140, 141), liveReview{threshold: 5, explore: true}, "slow-direct-restored", true, false},
		{"tiny relay probes faster than actual player", reading(false, 1, 1, 1), reading(true, 1, 1, 1), liveReview{threshold: 5, explore: true, playerRTT: 18}, "direct", true, true},
		{"actual player slow and standby still congested", reading(false, 1, 1, 1), reading(true, 140, 140, 141), liveReview{threshold: 5, explore: true, playerRTT: 18}, "slow-direct-restored", true, false},
		{"standby fails to improve on the player", reading(false, 1, 1, 1), reading(true, 16, 16, 16), liveReview{threshold: 5, explore: true, playerRTT: 18}, "restored", true, false},
		{"healthy player and probes", reading(false, 1, 1, 1), routeReading{}, liveReview{threshold: 5, explore: true, playerRTT: 4}, "keep", false, false},
		{"similar direct", reading(false, 17, 17, 17), reading(true, 18, 19, 19), liveReview{threshold: 5, explore: true}, "restored", true, false},
		{"slow direct missed a reply", reading(false, 16, 18, 20), reading(true, 139, 141), liveReview{threshold: 5, explore: true}, "restored", true, false},
		{"marginal advantage", reading(false, 21, 21, 21), reading(true, 20, 20, 20), liveReview{threshold: 14}, "restored", true, false},
		{"unreliable alternate", reading(false, 50, 51, 52), reading(true, 5, 5), liveReview{threshold: 14}, "restored", true, false},
		{"unverified original endpoint", routeReading{}, reading(true, 1, 1, 1), liveReview{threshold: 14}, "unavailable", false, false},
		{"unverified alternate endpoint", reading(true, 45, 45, 45), routeReading{}, liveReview{threshold: 14}, "restored", true, false},
		{"route type still old", reading(false, 28, 31, 33), reading(false, 4, 4, 4), liveReview{threshold: 14}, "restored", true, false},
		{"expired probes on original", reading(true), reading(false, 19, 20, 21), liveReview{threshold: 14}, "relay", true, true},
		{"player only spike", reading(true, 4, 4, 4), routeReading{}, liveReview{threshold: 14}, "keep", false, false},
		{"keep fast direct", reading(true, 9, 9, 9), routeReading{}, liveReview{threshold: 5, explore: true}, "healthy", false, false},
		{"direct slow since startup", reading(true, 16, 15, 17), reading(false, 7, 7, 8), liveReview{threshold: 5, explore: true, compareDirect: true}, "relay", true, true},
		{"direct now fast on real probes", reading(true, 4, 4, 5), routeReading{}, liveReview{threshold: 5, explore: true, compareDirect: true}, "keep", false, false},
		{"standby advantage below twenty percent", reading(true, 21, 21, 21), reading(false, 16, 16, 16), liveReview{threshold: 5, explore: true, compareDirect: true}, "restored", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads := 0
			didFinish, didKeep := false, false
			result := reviewLiveRoute(t.Context(), tc.req, func() routeReading {
				reads++
				if reads == 1 {
					return tc.old
				}
				return tc.next
			}, nil, func(from bool) (func(bool) bool, bool) {
				if from != tc.old.direct {
					t.Fatal("trial started on stale route")
				}
				return func(keep bool) bool { didFinish = true; didKeep = keep; return true }, true
			}, func() bool { return true })
			if result != tc.outcome || didFinish != tc.finished || didKeep != tc.keep {
				t.Fatalf("result %s, finished %v, retained %v", result, didFinish, didKeep)
			}
		})
	}
	for _, test := range []string{"before", "after", "cancelled", "replaced", "no fallback"} {
		t.Run(test, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			n := 0
			closed := false
			result := reviewLiveRoute(ctx, liveReview{threshold: 14}, func() routeReading {
				n++
				if n == 1 {
					return reading(true, 70, 75, 80)
				}
				if test == "cancelled" {
					cancel()
				}
				return reading(false, 4, 5, 6)
			}, nil, func(bool) (func(bool) bool, bool) {
				if test == "no fallback" {
					return nil, false
				}
				return func(keep bool) bool {
					closed = true
					if keep && test != "replaced" {
						t.Fatal("revoked path committed")
					}
					return test != "replaced"
				}, true
			}, func() bool { return test != "before" && !(test == "after" && n >= 2) })
			want := map[string]string{"before": "unavailable", "after": "restored", "cancelled": "restored", "replaced": "superseded", "no fallback": "no-alternative"}[test]
			if result != want || closed != (test != "before" && test != "no fallback") {
				t.Fatalf("%s %v", result, closed)
			}
		})
	}
}

func TestLiveRouteFavorsVerifiedDirectWithinFourMilliseconds(t *testing.T) {
	for _, tc := range []struct {
		name               string
		currentDirect      bool
		current, alternate []int
		trial              []int
		playerRTT          int
		outcome            string
	}{
		{"stable relay still checks for direct", false, []int{3, 3, 3}, []int{4, 4, 4}, []int{4, 4, 4}, 3, "direct"},
		{"relay at five gives way to direct at four", false, []int{5, 5, 5}, []int{4, 4, 4}, []int{4, 4, 4}, 5, "direct"},
		{"relay stays when one direct sample exceeds four", false, []int{3, 3, 3}, []int{2, 3, 5}, nil, 3, "standby-similar"},
		{"fast relay does not displace 4 ms direct", true, []int{4, 4, 4}, []int{2, 2, 2}, nil, 4, "keep"},
		{"direct at five gives way to relay at four", true, []int{5, 5, 5}, []int{4, 4, 4}, []int{4, 4, 4}, 5, "relay"},
		{"direct trial must still meet the goal", false, []int{5, 5, 5}, []int{4, 4, 4}, []int{5, 5, 5}, 5, "restored"},
		{"slow direct player despite healthy probes", true, []int{2, 2, 2}, []int{8, 8, 8}, []int{8, 8, 8}, 18, "relay"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			onDirect, tried, kept := tc.currentDirect, false, false
			request := liveReview{threshold: desktopTargetRTT + 1, explore: true, compareDirect: tc.currentDirect, playerRTT: tc.playerRTT}
			outcome := reviewLiveRoute(t.Context(), request, func() routeReading {
				samples := tc.current
				if tried {
					samples = tc.trial
				}
				return routeReading{routeQuality: routeQuality{samples: samples, direct: onDirect}, known: true}
			}, func(wantDirect bool) ([]int, bool) {
				if tried || wantDirect == onDirect {
					t.Fatal("standby must be measured before the media moves")
				}
				return tc.alternate, true
			}, func(fromDirect bool) (func(bool) bool, bool) {
				if tc.trial == nil || tried || fromDirect != onDirect {
					t.Fatal("unexpected live trial")
				}
				tried, onDirect = true, !fromDirect
				return func(keep bool) bool { kept = keep; return true }, true
			}, func() bool { return true })
			if outcome != tc.outcome || tried != (tc.trial != nil) || kept != (tc.outcome == "direct" || tc.outcome == "relay") {
				t.Fatalf("outcome %q, tried %v, kept %v", outcome, tried, kept)
			}
		})
	}
}

func TestPreviewKeepsMediaOnRelay(t *testing.T) {
	for _, tc := range []struct {
		name               string
		samples            []int
		supported, revoked bool
		final              int
		outcome            string
		moved              bool
	}{
		{"slow spare", []int{139, 140, 141}, true, false, 0, "standby-slow", false},
		{"small advantage", []int{16, 17, 17}, true, false, 0, "standby-similar", false},
		{"missing reply", []int{2, 2}, true, false, 0, "standby-partial", false},
		{"no authenticated replies", nil, true, false, 0, "standby-unavailable", false},
		{"revoked after preview", []int{1, 1, 1}, true, true, 0, "unavailable", false},
		{"confirmed faster", []int{1, 1, 1}, true, false, 2, "direct", true},
		{"only small probes were fast", []int{1, 1, 1}, true, false, 130, "slow-direct-restored", true},
		{"older peer uses negotiated trial", nil, false, false, 2, "direct", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			active, allowed, moved, kept := false, true, false, false
			result := reviewLiveRoute(t.Context(), liveReview{explore: true, threshold: 5, playerRTT: 18}, func() routeReading {
				ms := 3
				if active {
					ms = tc.final
				}
				return routeReading{routeQuality: routeQuality{samples: []int{ms, ms, ms}, direct: active}, known: true}
			}, func(direct bool) ([]int, bool) {
				if !direct {
					t.Fatal("expected standby direct")
				}
				allowed = !tc.revoked
				return tc.samples, tc.supported
			}, func(fromDirect bool) (func(bool) bool, bool) {
				if fromDirect || active {
					t.Fatal("unexpected original path")
				}
				active, moved = true, true
				return func(keep bool) bool { active, kept = keep, keep; return true }, true
			}, func() bool { return allowed })
			if result != tc.outcome || moved != tc.moved || kept != (result == "direct") || active != kept {
				t.Fatalf("result %s, moved %v, kept %v", result, moved, kept)
			}
		})
	}
}

func TestPreviewKeepsMediaOnDirect(t *testing.T) {
	for _, tc := range []struct {
		name      string
		relay     []int
		supported bool
		next      int
		want      string
		tries     bool
	}{
		{"slower relay", []int{90, 88, 92}, true, 0, "standby-slow", false},
		{"one lucky relay sample", []int{2, 89, 91}, true, 0, "standby-slow", false},
		{"similar relay", []int{39, 40, 42}, true, 0, "standby-similar", false},
		{"incomplete relay", []int{3, 2}, true, 0, "standby-partial", false},
		{"unreachable relay", nil, true, 0, "standby-unavailable", false},
		{"relay improves", []int{3, 3, 4}, true, 6, "relay", true},
		{"trial lost advantage", []int{3, 3, 4}, true, 79, "restored", true},
		{"older host", nil, false, 10, "relay", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			onDirect, tried, kept := true, false, false
			result := reviewLiveRoute(t.Context(), liveReview{threshold: 14}, func() routeReading {
				ms := 42
				if !onDirect {
					ms = tc.next
				}
				return routeReading{routeQuality: routeQuality{samples: []int{ms, ms, ms}, direct: onDirect}, known: true}
			}, func(direct bool) ([]int, bool) {
				if direct || !onDirect {
					t.Fatal("moved desktop before relay probe")
				}
				return tc.relay, tc.supported
			}, func(fromDirect bool) (func(bool) bool, bool) {
				if !fromDirect || !onDirect {
					t.Fatal("unexpected origin")
				}
				onDirect, tried = false, true
				return func(keep bool) bool { onDirect, kept = !keep, keep; return true }, true
			}, func() bool { return true })
			if result != tc.want || tried != tc.tries || kept != (result == "relay") || kept == onDirect {
				t.Fatalf("result %s, tried %t, kept %t", result, tried, kept)
			}
		})
	}
}
