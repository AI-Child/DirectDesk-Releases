package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type activeRosterTransport func(*http.Request) (*http.Response, error)

func (f activeRosterTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func TestActiveRosterRecoversFromTransientDirectoryFailure(t *testing.T) {
	lease := newPhoneGrantLease()
	t.Cleanup(lease.stop)
	if !lease.set(&phoneGrant{token: "fixture-only", expires: time.Now().Add(time.Minute)}) {
		t.Fatal("test grant was rejected")
	}
	a := &phoneAccount{owner: "owner", local: netip.MustParseAddr("192.0.2.2"), ctx: lease.ctx, grant: lease}
	status, data := http.StatusServiceUnavailable, ""
	original := accountHTTP
	t.Cleanup(func() { accountHTTP = original })
	accountHTTP = &http.Client{Transport: activeRosterTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/api/peers" || req.Header.Get("Authorization") != "Bearer fixture-only" {
			t.Fatal("unexpected directory request")
		}
		if err := req.Context().Err(); err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(data))}, nil
	})}
	previous := []phonePeer{
		{ID: "phone", Owner: "owner", IP: "192.0.2.2", Hostname: "directdesk-phone"},
		{ID: "viewer", Owner: "owner", IP: "192.0.2.3", Hostname: "directdesk-computer", Connected: true},
	}
	a.cacheRoster(previous)
	if peers, err := a.activeRoster(t.Context()); err != nil || len(peers) != 2 || peers[1] != previous[1] {
		t.Fatalf("temporary outage did not retain the verified roster: %v", err)
	}
	for _, denied := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		a.cacheRoster(previous)
		status = denied
		if peers, err := a.activeRoster(t.Context()); len(peers) != 0 || err == nil || errors.Is(err, errAccount) || errors.Is(err, errUnavailable) {
			t.Errorf("directory %d must deny access without clearing login: %v", denied, err)
		}
		status = http.StatusServiceUnavailable
		if peers, err := a.activeRoster(t.Context()); len(peers) != 0 || err == nil {
			t.Errorf("directory outage reused roster after %d", denied)
		}
	}
	status = http.StatusServiceUnavailable
	a.cacheRoster(previous)
	a.pathRosterAt = time.Now().Add(-46 * time.Second)
	if _, err := a.activeRoster(t.Context()); !errors.Is(err, errUnavailable) {
		t.Fatalf("expired verified roster was accepted: %v", err)
	}
	a.cacheRoster(previous)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := a.activeRoster(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled share attempted to reuse authorization: %v", err)
	}
	status = http.StatusOK
	data = "[{\"id\":\"phone\",\"user_id\":\"owner\",\"ip\":\"192.0.2.2\",\"hostname\":\"directdesk-phone\"}]"
	if peers, err := a.activeRoster(t.Context()); err != nil || len(peers) != 1 || peers[0].ID != "phone" {
		t.Fatalf("a successful directory read did not remove the revoked peer: %v", err)
	}
	data = "[]"
	if peers, err := a.activeRoster(t.Context()); len(peers) != 0 || !errors.Is(err, errIdentity) || errors.Is(err, errUnavailable) {
		t.Fatalf("missing local device was treated as an outage during a live session: %v", err)
	}
}

func TestNetworkGrantFailureDoesNotRevokeSavedLogin(t *testing.T) {
	original := accountHTTP
	t.Cleanup(func() { accountHTTP = original })
	dir := t.TempDir()
	if _, err := startPhone(dir, "expired", time.Now().Add(-time.Second)); err == nil || errors.Is(err, errAccount) {
		t.Errorf("expired network grant affected saved login: %v", err)
	}
	for _, tc := range []struct {
		status int
		body   string
		reauth bool
	}{
		{401, "", false}, {403, "", false}, {200, "{}", false},
		{200, `{"id":"test","is_blocked":true}`, true},
		{200, `{"id":"test","pending_approval":true}`, true},
	} {
		accountHTTP = &http.Client{Transport: activeRosterTransport(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path != "/api/users/current" {
				t.Fatal("unverified owner accessed peers")
			}
			return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
		})}
		if _, err := startPhone(dir, "fixture", time.Now().Add(time.Minute)); err == nil || errors.Is(err, errAccount) != tc.reauth {
			t.Errorf("unexpected login decision for %d %s: %v", tc.status, tc.body, err)
		}
	}
}

func TestPhoneStartupWaitsForVerifiedLocalRegistration(t *testing.T) {
	local := netip.MustParseAddr("100.64.0.2")
	self := phonePeer{ID: "fixture-phone", Owner: "fixture-owner", IP: local.String(), Hostname: "directdesk-phone-fixture"}
	synctest.Test(t, func(t *testing.T) {
		started := time.Now()
		reads := 0
		peers, err := waitForPhoneRegistration(t.Context(), self.Owner, local, func(context.Context) ([]phonePeer, error) {
			reads++
			if reads < 3 {
				return nil, nil
			}
			return []phonePeer{self}, nil
		})
		if err != nil || reads != 3 || time.Since(started) != 2*time.Second || len(peers) != 1 || peers[0] != self {
			t.Fatalf("delayed verified peer did not join: %v, reads %d", err, reads)
		}

		reads = 0
		peers, err = waitForPhoneRegistration(t.Context(), self.Owner, local, func(context.Context) ([]phonePeer, error) {
			reads++
			return nil, nil
		})
		if !errors.Is(err, errUnavailable) || peers != nil || reads != 4 {
			t.Fatalf("unregistered phone was not left in retryable startup: %v, reads %d", err, reads)
		}

		timeout, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		reads = 0
		peers, err = waitForPhoneRegistration(timeout, self.Owner, local, func(context.Context) ([]phonePeer, error) {
			reads++
			return nil, nil
		})
		if !errors.Is(err, errUnavailable) || peers != nil || reads != 1 {
			t.Fatalf("startup waited beyond its deadline: %v, reads %d", err, reads)
		}
	})

	otherOwner, expired, unapproved := self, self, self
	otherOwner.Owner = "other-owner"
	expired.Expired = true
	unapproved.Pending = true
	for _, roster := range [][]phonePeer{{otherOwner}, {expired}, {unapproved}, {self, self}} {
		reads := 0
		peers, err := waitForPhoneRegistration(t.Context(), self.Owner, local, func(context.Context) ([]phonePeer, error) {
			reads++
			return roster, nil
		})
		if err != errIdentity || peers != nil || reads != 1 {
			t.Fatalf("unverified registration treated as delayed: %v, reads %d", err, reads)
		}
	}
}
