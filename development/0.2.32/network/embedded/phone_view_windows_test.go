package main

import (
	"strings"
	"testing"
)

func TestPhoneViewerReportsFirstRenderedFrame(t *testing.T) {
	var got [2]int
	calls := 0
	trace := &phoneViewTrace{firstFrame: func(width, height int) { calls++; got = [2]int{width, height} }}
	for _, chunk := range []string{
		strings.Repeat("x", 200), "first-frame 720 1280\n",
		"first-frame 720 0\nfirst-frame 5000 10\n", "first-", "frame 720 1280\r\n",
		"first-frame 1280 720\n",
	} {
		if written, err := trace.Write([]byte(chunk)); written != len(chunk) || err != nil {
			t.Fatalf("could not consume child output: %d, %v", written, err)
		}
	}
	if calls != 1 || got != [2]int{720, 1280} {
		t.Fatalf("expected only the first valid render event, got %d events, %v", calls, got)
	}
}

func TestPhoneViewerIdleFollowsRenderedFramesOnly(t *testing.T) {
	var events []bool
	trace := &phoneViewTrace{
		firstFrame:  func(int, int) {},
		idleChanged: func(idle bool) { events = append(events, idle) },
	}
	for _, s := range []string{
		"frame-idle\nfirst-packet\nframe-resumed\nfirst-frame 0 1280\nframe-idle\n",
		"first-frame 564 1280\r\nframe-resumed\nframe-idle extra\nframe-",
		"idle\r\nframe-idle\nfirst-packet\nfirst-frame 564 1280\n",
		strings.Repeat("x", 129), "frame-resumed\nframe-res", "umed\r\n",
		"frame-resumed\nframe-idle\nframe-resumed\n",
	} {
		_, _ = trace.Write([]byte(s))
	}
	if len(events) != 4 || !events[0] || events[1] || !events[2] || events[3] {
		t.Fatalf("unexpected idle transitions: %v", events)
	}
}

func TestPhoneViewerOnlyForwardsBoundedGestureAfterPicture(t *testing.T) {
	var received []phoneGesture
	var epochs []uint32
	trace := &phoneViewTrace{firstFrame: func(int, int) {}, touch: func(epoch uint32, gesture phoneGesture) {
		epochs = append(epochs, epoch)
		received = append(received, gesture)
	}}
	for _, event := range []string{
		"phone-gesture 1 100 0 100 0 50\n", "first-frame 720 1280\n",
		"phone-gesture 0 100 0 100 0 50\n", "phone-gesture 536870912 100 0 100 0 50\n",
		"phone-gesture 1 10001 0 100 0 50\n", "phone-gesture 1 100 0 100 0 8000\n",
		"phone-gesture 2500 3300 8000 7200 400\n", "phone-gesture 5 2500 3300 8000 7200 400\n",
	} {
		if _, err := trace.Write([]byte(event)); err != nil {
			t.Fatal(err)
		}
	}
	if len(received) != 1 || epochs[0] != 5 || received[0] != (phoneGesture{2500, 3300, 8000, 7200, 400}) {
		t.Fatalf("unexpected gesture events: %v", received)
	}
}
