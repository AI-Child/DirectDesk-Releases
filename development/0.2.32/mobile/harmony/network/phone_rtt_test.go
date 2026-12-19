package main

import (
	"context"
	"testing"
	"time"
)

func TestPhonePlayerRTTTriggersDirectReview(t *testing.T) {
	var readings phoneStreamReadings
	var health liveRouteHealth
	relay := peerPath{direct: false}
	now := time.Unix(10, 0)
	var req liveReview
	var ok bool
	for range 3 {
		readings.recordPath(relay, binding{}, 9, now)
		now = now.Add(2 * time.Second)
	}
	for _, ms := range []int{574, 588, 593, 588, 574} {
		reading := readings.recordPath(relay, binding{}, 9, now)
		readings.reportPlayer(reading, ms, now)
		req, ok = health.observe(now, readings.pathRTT(reading, now))
		now = now.Add(2 * time.Second)
	}
	if !ok || !req.severeDelay || req.playerRTT != 588 {
		t.Fatalf("slow stream did not trigger a review: %+v", req)
	}
	committed := false
	measureDirect := false
	result := reviewLiveRoute(context.Background(), req, func() routeReading {
		samples := []int{8, 9, 9}
		if measureDirect {
			samples = []int{12, 13, 14}
		}
		return routeReading{known: true, routeQuality: routeQuality{direct: measureDirect, samples: samples}}
	}, func(wantDirect bool) ([]int, bool) {
		if !wantDirect {
			t.Fatal("expected a direct standby candidate")
		}
		return []int{12, 13, 14}, true
	}, func(currentDirect bool) (func(bool) bool, bool) {
		if currentDirect {
			t.Fatal("expected an active relay")
		}
		measureDirect = true
		return func(keep bool) bool { committed = keep; return true }, true
	}, func() bool { return true })
	if result != "direct" || !committed {
		t.Fatalf("did not select the faster path: result=%s committed=%t", result, committed)
	}
}

func TestPhoneHandoverUsesFreshProbeBeforeAcceptingPlayerRTT(t *testing.T) {
	var readings phoneStreamReadings
	relay := peerPath{relay: "relay", protocol: "quic"}
	direct := peerPath{direct: true, remoteEndpoint: "desktop"}
	start := time.Unix(10, 0)
	for elapsed := 0; elapsed <= 6; elapsed += 2 {
		now := start.Add(time.Duration(elapsed) * time.Second)
		old := readings.recordPath(relay, binding{}, 100, now)
		readings.reportPlayer(old, 350, now)
	}
	old := readings.observed.Load()
	now := start.Add(8 * time.Second)
	if got := readings.pathRTT(old, now); got != 350 {
		t.Fatalf("stable relay RTT = %d, want player RTT 350", got)
	}
	newPath := readings.recordPath(direct, binding{}, 12, now)
	readings.reportPlayer(old, 350, now)
	readings.reportPlayer(newPath, 350, now)
	if got := readings.pathRTT(newPath, now); newPath.Route != "direct" || got != 12 {
		t.Fatalf("new path = %s %d ms, want fresh direct probe", newPath.Route, got)
	}
	for range 3 {
		now = now.Add(2 * time.Second)
		newPath = readings.recordPath(direct, binding{}, 12, now)
		readings.reportPlayer(newPath, 16, now)
	}
	if got := readings.pathRTT(newPath, now); got != 16 {
		t.Fatalf("stable direct RTT = %d, want fresh player RTT 16", got)
	}
	if got := readings.pathRTT(newPath, now.Add(6*time.Second)); got != 12 {
		t.Fatalf("expired player RTT overrode current probe: %d", got)
	}
	readings.observed.Store(nil)
	now = now.Add(time.Second)
	newPath = readings.recordPath(direct, binding{}, 0, now)
	readings.reportPlayer(newPath, 16, now)
	if got := readings.pathRTT(newPath, now); got != 0 {
		t.Fatalf("same endpoints after an outage inherited the previous RTT: %d", got)
	}
}
