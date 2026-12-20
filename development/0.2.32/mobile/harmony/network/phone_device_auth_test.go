package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/netbirdio/netbird/client/embed"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestMobileStartRotatesOnlyVerifiedAccountOnExistingEngine(t *testing.T) {
	lease := newPhoneGrantLease()
	defer lease.stop()
	lease.set(&phoneGrant{"initial", time.Now().Add(time.Minute)})
	savedClient, savedAccount := accountHTTP, phone.current
	defer func() { accountHTTP, phone.current = savedClient, savedAccount }()
	account := &phoneAccount{
		engine: &embed.Client{}, owner: "owner", localID: "controller", dir: t.TempDir(),
		local: netip.MustParseAddr("100.66.1.2"), grant: lease, ctx: lease.ctx,
	}
	phone.current = account
	reads := 0
	accountHTTP = &http.Client{Transport: activeRosterTransport(func(r *http.Request) (*http.Response, error) {
		reads++
		var data string
		switch r.URL.Path {
		case "/api/users/current":
			data = `{"id":"owner"}`
			if r.Header.Get("Authorization") == "Bearer blocked" {
				data = `{"id":"owner","is_blocked":true}`
			}
		case "/api/peers":
			data = `[{"id":"controller","user_id":"owner","ip":"100.66.1.2","hostname":"directdesk-phone-fixture"}]`
		default:
			t.Fatalf("unexpected request %s", r.URL.Path)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(data))}, nil
	})}
	until := time.Now().Add(time.Hour)
	if _, err := startPhone(account.dir, "blocked", until); err != errAccount || lease.current().token != "initial" || reads != 1 {
		t.Fatal("an unverified replacement was accepted")
	}
	for range 2 {
		got, err := startPhone(account.dir, "fresh", until)
		if err != nil || got != account.local.String() || phone.current != account || lease.current().token != "fresh" {
			t.Fatal("verified refresh lost the existing network session")
		}
	}
	if reads != 3 || len(account.pathRoster) != 1 || account.pathRoster[0].ID != account.localID {
		t.Fatal("did not recheck the roster once for the distinct grant")
	}
}

type mobileAuthFixture struct {
	deadline time.Time
	extend   func(context.Context, string) error
}

func (f *mobileAuthFixture) DeviceAuthDeadline() time.Time { return f.deadline }
func (f *mobileAuthFixture) ExtendDeviceAuth(ctx context.Context, token string) error {
	return f.extend(ctx, token)
}

func TestMobileDeviceDeadlineSurvivesRepeatedRotations(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lease := newPhoneGrantLease()
		defer lease.stop()
		session := lease.ctx
		start := time.Now()
		original := start.Add(24 * time.Hour)
		client := &mobileAuthFixture{deadline: original}
		attempts, accepted := 0, 0
		seen := map[string]bool{"registration": true}
		client.extend = func(ctx context.Context, token string) error {
			if ctx.Err() != nil || seen[token] || token != lease.current().token {
				t.Error("device renewal used an expired, consumed or superseded grant")
			}
			seen[token] = true
			attempts++
			if attempts == 1 {
				return status.Error(codes.Unavailable, "temporary outage")
			}
			accepted++
			client.deadline = time.Now().Add(24 * time.Hour)
			return nil
		}
		if !lease.set(&phoneGrant{"registration", start.Add(time.Hour)}) {
			t.Fatal("initial login failed")
		}
		for i := range 52 {
			time.Sleep(59 * time.Minute)
			if !client.deadline.After(time.Now()) {
				t.Fatal("server deadline elapsed before the next rotation")
			}
			grant := &phoneGrant{fmt.Sprintf("fresh-%d", i), time.Now().Add(time.Hour)}
			if !rotatePhoneGrant(lease, client, grant) {
				t.Fatal("verified rotation failed")
			}
			synctest.Wait()
			if i < 22 && attempts != 0 {
				t.Fatal("unnecessary request far from expiration")
			}
			if attempts == 1 && !client.deadline.Equal(original) {
				t.Fatal("the caller invented a deadline after the outage")
			}
			if session != lease.ctx || session.Err() != nil || lease.current() != grant {
				t.Fatal("rotation tore down a working session")
			}
		}
		if accepted < 2 || time.Since(start) < 48*time.Hour || !client.deadline.After(time.Now()) {
			t.Fatal("failed to cross two daily device authorization periods")
		}
	})
}

func TestMobileDeviceRejectionAndLostReply(t *testing.T) {
	for _, tc := range []struct {
		code    codes.Code
		message string
		reject  bool
	}{
		{codes.PermissionDenied, "wrong owner", true},
		{codes.NotFound, "removed", true},
		{codes.Unauthenticated, "denied", true},
		{codes.Unauthenticated, "JWT already used", false},
		{codes.Unavailable, "gateway", false},
		{codes.Unimplemented, "older server", false},
	} {
		t.Run(tc.message, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				lease := newPhoneGrantLease()
				defer lease.stop()
				lease.set(&phoneGrant{"original", time.Now().Add(time.Minute)})
				calls := 0
				original := time.Now().Add(15 * time.Second)
				client := &mobileAuthFixture{original, func(ctx context.Context, token string) error {
					calls++
					if until, ok := ctx.Deadline(); !ok || until.After(original) || token != "new" {
						t.Error("request was not bound to the new grant and current deadline")
					}
					return fmt.Errorf("management: %w", status.Error(tc.code, tc.message))
				}}
				rotatePhoneGrant(lease, client, &phoneGrant{"new", time.Now().Add(time.Hour)})
				synctest.Wait()
				if calls != 1 || (lease.current() == nil) != tc.reject || (lease.ctx.Err() != nil) != tc.reject {
					t.Fatal("renewal classified an authorization outcome incorrectly")
				}
			})
		})
	}
}

func TestMobileLateExtensionAndLogout(t *testing.T) {
	for _, logout := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			lease := newPhoneGrantLease()
			defer lease.stop()
			lease.set(&phoneGrant{"original", time.Now().Add(time.Minute)})
			finish := make(chan struct{})
			calls := 0
			client := &mobileAuthFixture{time.Now().Add(time.Minute), func(ctx context.Context, token string) error {
				calls++
				<-finish
				if logout && ctx.Err() == nil {
					t.Error("logout did not cancel pending renewal")
				}
				return status.Error(codes.PermissionDenied, "previous grant refused")
			}}
			middle := &phoneGrant{"middle", time.Now().Add(time.Hour)}
			if !rotatePhoneGrant(lease, client, middle) || rotatePhoneGrant(lease, client, middle) {
				t.Fatal("replayed the registration token or an existing grant")
			}
			synctest.Wait()
			latest := &phoneGrant{"latest", time.Now().Add(time.Hour)}
			if logout {
				lease.stop()
			} else {
				client.deadline = time.Time{}
				if !rotatePhoneGrant(lease, client, latest) {
					t.Fatal("rotation failed with device expiration disabled")
				}
			}
			close(finish)
			synctest.Wait()
			if calls != 1 || (logout && lease.current() != nil) || (!logout && lease.current() != latest) {
				t.Fatal("late completion changed the current session")
			}
			client.deadline = time.Now().Add(-time.Second)
			if rotatePhoneGrant(lease, client, &phoneGrant{"late", time.Now().Add(time.Hour)}) {
				t.Fatal("renewal revived an expired or signed-out device")
			}
		})
	}
}
