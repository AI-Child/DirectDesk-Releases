package main

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestLiveMetricsDuringSlowRoster(t *testing.T) {
	for _, change := range []string{"none", "replaced", "renewed"} {
		t.Run(change, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				old := accountHTTP
				defer func() { accountHTTP = old }()
				lease := newPhoneGrantLease()
				if !lease.set(&phoneGrant{token: "fixture-only", expires: time.Now().Add(time.Minute)}) {
					t.Fatal("no lease")
				}
				ctx, cancel := context.WithCancel(lease.ctx)
				done := make(chan struct{})
				close(done)
				a := &phoneAccount{ctx: lease.ctx, grant: lease, selected: "home", route: &streamForwarder{ctx: ctx, cancel: cancel, done: done}}
				phone.current = a
				started, finish := make(chan struct{}), make(chan struct{})
				accountHTTP = &http.Client{Transport: activeRosterTransport(func(req *http.Request) (*http.Response, error) {
					close(started)
					<-finish
					return &http.Response{StatusCode: 403, Body: io.NopCloser(strings.NewReader(""))}, nil
				})}
				go watchPhone(a)
				<-started
				time.Sleep(3 * time.Second)
				free := phone.TryLock()
				if free {
					if change == "replaced" {
						a.route = &streamForwarder{ctx: ctx, cancel: cancel, done: done}
					}
					if change == "renewed" {
						if !lease.set(&phoneGrant{token: "renewed", expires: time.Now().Add(time.Minute)}) {
							t.Fatal("no renewal")
						}
					}
					phone.Unlock()
				}
				close(finish)
				synctest.Wait()
				if change == "none" && a.route != nil {
					t.Error("revoked session must stop")
				}
				if change != "none" && a.route == nil {
					t.Error("obsolete response closed a new stream or grant")
				}
				phone.Lock()
				phone.current = nil
				phone.Unlock()
				lease.stop()
				synctest.Wait()
				if !free {
					t.Error("live path metrics blocked by slow account directory")
				}
			})
		})
	}
}
