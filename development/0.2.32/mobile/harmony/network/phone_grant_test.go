package main

import (
	"testing"
	"testing/synctest"
	"time"
)

func TestPhoneGrantRenewalPreservesSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lease := newPhoneGrantLease()
		defer lease.stop()
		initial := &phoneGrant{token: "initial", expires: time.Now().Add(10 * time.Second)}
		if !lease.set(initial) {
			t.Fatal("failed to install the initial grant")
		}
		session := lease.ctx
		time.Sleep(9 * time.Second)
		renewed := &phoneGrant{token: "renewed", expires: time.Now().Add(20 * time.Second)}
		if !lease.set(renewed) {
			t.Fatal("failed to install the verified renewal")
		}
		time.Sleep(2 * time.Second)
		if lease.ctx != session || session.Err() != nil || lease.current() != renewed {
			t.Fatal("the previous deadline disrupted a renewed session")
		}
		for range 5 {
			time.Sleep(time.Until(renewed.expires) - time.Second)
			renewed = &phoneGrant{token: "another verified grant", expires: time.Now().Add(20 * time.Second)}
			if !lease.set(renewed) || lease.ctx != session || session.Err() != nil {
				t.Fatal("a repeated renewal disrupted the same session")
			}
		}
		time.Sleep(time.Until(renewed.expires))
		synctest.Wait()
		if session.Err() == nil || lease.current() != nil {
			t.Fatal("the session survived the renewed grant's deadline")
		}
		if lease.set(&phoneGrant{token: "too late", expires: time.Now().Add(time.Hour)}) {
			t.Fatal("a finished session was revived")
		}
	})
}

func TestPhoneGrantLogoutCancelsAllRenewals(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lease := newPhoneGrantLease()
		if lease.set(&phoneGrant{token: "expired", expires: time.Now()}) {
			t.Fatal("the lease accepted an already expired grant")
		}
		valid := &phoneGrant{token: "valid", expires: time.Now().Add(time.Minute)}
		if !lease.set(valid) {
			t.Fatal("failed to install the initial grant")
		}
		lease.stop()
		if lease.ctx.Err() == nil || lease.current() != nil || lease.set(valid) {
			t.Fatal("logout did not stop the lease and clear the grant")
		}
	})
}
