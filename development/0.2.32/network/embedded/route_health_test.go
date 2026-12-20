package main

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

func TestRouteReviewCancellationKeepsItsSlotUntilRollback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var review streamRouteReview
		rollback := make(chan struct{})
		cancelled := make(chan struct{})
		request := liveReview{playerRTT: 180, explore: true}
		review.start(t.Context(), request, func(ctx context.Context, timeout time.Duration) string {
			<-ctx.Done()
			close(cancelled)
			<-rollback
			return "restored"
		})
		if _, _, done := review.poll(true); done || review.result == nil {
			t.Fatal("review slot was released before a result")
		}
		if _, _, done := review.poll(false); done || review.result == nil {
			t.Fatal("video loss released the slot before the trial rolled back")
		}
		<-cancelled
		if _, _, done := review.poll(true); done {
			t.Fatal("a new path trial could start during rollback")
		}
		close(rollback)
		synctest.Wait()
		got, outcome, done := review.poll(true)
		if !done || got != request || outcome != "restored" || review.result != nil {
			t.Fatalf("review did not finish cleanly: %v %s %v", got, outcome, done)
		}
	})
}

func TestOutageStandbyProbeGetsSingleConfirmation(t *testing.T) {
	start := time.Unix(1000, 0)
	exploration := liveReview{explore: true}
	var h liveRouteHealth
	h.recoveredFromOutage(start, "relay")
	first := h.nextExplore
	h.reviewed(first, exploration, "standby-unavailable")
	if due := h.nextExplore.Sub(first); due != livePartialRecheck {
		t.Fatalf("the first unanswered probe waited %s for its confirmation", due)
	}
	for tick := -2; tick <= 3; tick++ {
		now := first.Add(time.Duration(2*tick) * time.Second)
		request, due := h.observe(now, 4)
		if due != (now.Equal(h.nextExplore)) || due && !request.explore {
			t.Fatalf("confirmation at %s: %+v, due=%t", now.Sub(first), request, due)
		}
	}
	for _, nextResult := range []string{"standby-unavailable", "standby-partial"} {
		confirmation := h
		second := confirmation.nextExplore
		confirmation.reviewed(second, exploration, nextResult)
		if confirmation.nextExplore.Sub(second) != 2*liveRecoveryCheck {
			t.Fatalf("a confirmation with outcome %s got another early probe", nextResult)
		}
	}
	h.reviewed(h.nextExplore, exploration, "direct")
	flap := h.directSince.Add(12 * time.Second)
	h.recoveredFromOutage(flap, "relay")
	if h.confirmOutageProbe || h.nextExplore.Sub(flap) < 2*liveRecoveryCheck {
		t.Fatal("the early confirmation was rearmed after a quick second outage")
	}
}

func TestAutomaticRelayChangeStartsDirectReviewWithoutDiscardingFlapBackoff(t *testing.T) {
	start := time.Unix(1000, 0)
	var h liveRouteHealth
	h.observePath(start, true)
	h.reviewed(start, liveReview{explore: true}, "healthy")
	oldDeadline := h.nextExplore
	fallback := start.Add(40 * time.Second)
	for i := 0; i <= 5; i++ {
		now := fallback.Add(time.Duration(2*i) * time.Second)
		h.observePath(now, false)
		review, due := h.observe(now, 32)
		if due != (i == 5) || (due && (!review.explore || review.playerRTT != 32)) {
			t.Fatalf("relay observed for %s: review %+v due=%t (previous direct deadline %s)",
				now.Sub(fallback), review, due, oldDeadline.Sub(now))
		}
	}
	recovered := fallback.Add(liveDirectFollowup + time.Second)
	h.observePath(recovered, true)
	h.observePath(recovered.Add(2*time.Second), true)
	if h.directSince != recovered {
		t.Fatal("repeated direct notifications re-armed the recovery timestamp")
	}
	flapped := recovered.Add(12 * time.Second)
	h.observePath(flapped, false)
	if h.nextExplore != flapped.Add(2*liveRecoveryCheck) || h.confirmOutageProbe {
		t.Fatal("an automatically reselected but unstable direct path skipped its backoff")
	}
	h.observePath(flapped.Add(2*time.Second), false)
	if h.nextExplore != flapped.Add(2*liveRecoveryCheck) {
		t.Fatal("repeated relay notifications changed the scheduled retry")
	}
}

func TestStableDirectChecksStandbyAfterSustainedSmallSlowdown(t *testing.T) {
	start := time.Unix(5000, 0)
	var health liveRouteHealth
	health.observePath(start, true)
	health.reviewed(start, liveReview{explore: true}, "healthy")
	now := start
	for _, sample := range []int{3, 4, 3, 4, 3, 7, 3, 4, 3, 4, 3} {
		if _, due := health.observe(now, sample); due {
			t.Fatal("a lone spike triggered an early standby check")
		}
		now = now.Add(2 * time.Second)
	}
	for i, sample := range []int{7, 3, 7, 4, 7} {
		req, due := health.observe(now, sample)
		if due != (i == 4) {
			t.Fatalf("at sample %d of the oscillating link: review due = %t", i+1, due)
		}
		if due {
			if !req.explore || !req.compareDirect || req.playerRTT != 7 || !now.Before(start.Add(liveStablePeriod)) {
				t.Fatalf("small sustained slowdown did not request an early comparison: %+v", req)
			}
			health.reviewed(now, req, "standby-similar")
		}
		now = now.Add(2 * time.Second)
	}
	for ; now.Before(health.nextExplore); now = now.Add(2 * time.Second) {
		if _, due := health.observe(now, 7); due {
			t.Fatal("the same slowdown bypassed the retry window")
		}
	}
}

func TestLiveReachableDirectRecheckedBeforeBackoff(t *testing.T) {
	start := time.Unix(8000, 0)
	for _, activeDirect := range []bool{false, true} {
		var h liveRouteHealth
		h.observePath(start, activeDirect)
		var delays []time.Duration
		var last time.Duration
		for elapsed := time.Duration(0); elapsed <= 6*time.Minute; elapsed += 2 * time.Second {
			now := start.Add(elapsed)
			req, due := h.observe(now, 9)
			if !due {
				continue
			}
			if !req.explore || !req.compareDirect {
				t.Fatalf("missing comparison: %+v", req)
			}
			outcome := reviewLiveRoute(t.Context(), req, func() routeReading {
				return routeReading{known: true, routeQuality: routeQuality{direct: activeDirect, samples: []int{9, 9, 9}}}
			}, func(direct bool) ([]int, bool) {
				if direct == activeDirect {
					t.Fatal("wrong standby")
				}
				return []int{9, 9, 9}, true
			}, func(bool) (func(bool) bool, bool) { t.Fatal("no gain should never move video"); return nil, false }, func() bool { return true })
			if outcome != "standby-similar" {
				t.Fatal(outcome)
			}
			h.reviewed(now, req, outcome)
			if last != 0 {
				delays = append(delays, elapsed-last)
			}
			last = elapsed
		}
		t.Logf("on direct=%t, intervals %v, next %v", activeDirect, delays, h.nextExplore.Sub(start.Add(last)))
		if len(delays) == 0 || h.nextExplore.Sub(start.Add(last)) != liveRecoveryCheck {
			t.Error("a responsive spare inherited the offline retry delay")
		}
		for _, d := range delays {
			if d != liveRecoveryCheck {
				t.Errorf("unexpected delay %v", d)
				break
			}
		}
	}
}

func TestLiveDirectHandoverDoesNotAssumeMediaHealthy(t *testing.T) {
	start := time.Unix(8000, 0)
	for _, rtt := range []int{3, 12} {
		var h liveRouteHealth
		h.recoveredFromOutage(start, "direct")
		for elapsed := time.Duration(0); elapsed <= liveStablePeriod; elapsed += 2 * time.Second {
			now := start.Add(elapsed)
			req, due := h.observe(now, rtt)
			if !due {
				continue
			}
			t.Logf("rtt=%d first assessment=%s compare=%t", rtt, elapsed, req.compareDirect)
			if elapsed > liveRecoveryCheck || !req.explore || req.compareDirect != (rtt > desktopTargetRTT) {
				t.Errorf("media check at %v: %+v", elapsed, req)
			}
			if req.compareDirect {
				break
			}
			h.reviewed(now, req, "healthy")
			if h.nextExplore != now.Add(liveStablePeriod) {
				t.Fatal("healthy direct did not settle")
			}
			break
		}
		if h.last.After(start.Add(liveRecoveryCheck)) {
			t.Error("no prompt assessment")
		}
	}
}

func TestLiveSimilarSparePreservesSafetyDelays(t *testing.T) {
	start := time.Unix(8000, 0)
	for _, tc := range []struct {
		flap   bool
		player int
	}{{true, 9}, {false, 4}, {false, 0}} {
		var h liveRouteHealth
		if tc.flap {
			h.reviewed(start, liveReview{}, "direct")
			h.reviewed(start.Add(time.Second), liveReview{}, "relay")
		}
		now := start.Add(time.Minute)
		h.reviewed(now, liveReview{explore: true, playerRTT: tc.player}, "standby-similar")
		if h.nextExplore.Before(now.Add(2 * liveRecoveryCheck)) {
			t.Fatal("unstable route or healthy player lost backoff")
		}
	}
}
