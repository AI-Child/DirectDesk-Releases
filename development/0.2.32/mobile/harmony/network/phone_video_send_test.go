package main

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

func TestPhoneTouchDropsGesturesFromClosedTransport(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		grant := newPhoneGrantLease()
		defer grant.stop()
		if !grant.set(&phoneGrant{expires: time.Now().Add(time.Minute)}) {
			t.Fatal("failed to establish the phone grant")
		}
		media := newPhoneVideoSource(grant.ctx)
		defer media.finish(phoneVideoStopped)
		if !media.approve() {
			t.Fatal("failed to approve phone sharing")
		}
		sender := &phoneVideoSender{owner: &phoneAccount{grant: grant}, media: media}
		sender.touch.Store(true)

		first, stopFirst := context.WithCancel(media.ctx)
		defer stopFirst()
		go media.produce(first, nil)
		synctest.Wait()
		oldGesture := phoneGesture{100, 100, 100, 100, 80}
		sender.offerTouch(first, oldGesture)
		stopFirst()
		if _, ok := sender.pollTouch(); ok {
			t.Fatal("a pending gesture was accepted after its connection closed")
		}

		media.resetTransport()
		second, stopSecond := context.WithCancel(media.ctx)
		defer stopSecond()
		go media.produce(second, nil)
		synctest.Wait()
		currentGesture := phoneGesture{200, 200, 200, 200, 80}
		sender.offerTouch(second, currentGesture)
		sender.offerTouch(first, oldGesture)
		if got, ok := sender.pollTouch(); !ok || got != currentGesture {
			t.Fatalf("expected the current connection's gesture, got %v, accepted=%v", got, ok)
		}
		if _, ok := sender.pollTouch(); ok {
			t.Fatal("a gesture was delivered twice")
		}
	})
}
