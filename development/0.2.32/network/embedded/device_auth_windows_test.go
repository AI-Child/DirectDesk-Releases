package main

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type deviceAuthFixture struct {
	deadline time.Time
	extend   func(context.Context, string) error
}

func (f deviceAuthFixture) DeviceAuthDeadline() time.Time { return f.deadline }

func (f deviceAuthFixture) ExtendDeviceAuth(ctx context.Context, jwt string) error {
	return f.extend(ctx, jwt)
}

func TestDeviceSessionRenewalRequiresVerifiedRenewableGrantAndLiveDeadline(t *testing.T) {
	now := time.Now()
	grant := sessionToken{Access: "registered-access", Refresh: "registered-renewal", Expires: now.Add(time.Hour)}
	fixture := deviceAuthFixture{deadline: now.Add(time.Minute)}
	for _, tc := range []struct {
		label    string
		deadline time.Time
		grant    sessionToken
		fresh    sessionToken
	}{
		{"disabled policy", time.Time{}, grant, sessionToken{}},
		{"already expired peer", now.Add(-time.Second), grant, sessionToken{}},
		{"far from device expiry", now.Add(time.Hour), grant, sessionToken{}},
		{"no renewal grant", fixture.deadline, sessionToken{Access: grant.Access, Expires: grant.Expires}, sessionToken{}},
		{"token expires during RPC", fixture.deadline, grant, sessionToken{Access: "fresh-but-short", Expires: now.Add(time.Second)}},
		{"empty registration token", fixture.deadline, grant, sessionToken{Expires: grant.Expires}},
		{"issuer returned registration token again", fixture.deadline, grant, grant},
	} {
		t.Run(tc.label, func(t *testing.T) {
			var renew deviceSessionRenewal
			fixture.deadline = tc.deadline
			err := renew.start(t.Context(), fixture, tc.grant, now, func() (sessionToken, error) { return tc.fresh, nil })
			if err != nil || renew.result != nil {
				t.Fatal("started extension without a valid reason and grant")
			}
		})
	}
}

func TestDeviceSessionRenewalUsesFreshRegistrationTokenAndWaitsForServer(t *testing.T) {
	now := time.Now()
	grant := sessionToken{Access: "directory-access", ID: "registered-device-token", UseID: true,
		Refresh: "registered-renewal", Expires: now.Add(time.Hour)}
	fresh := grant
	fresh.ID = "fresh-device-token"
	for _, tc := range []struct {
		label   string
		status  codes.Code
		message string
		denied  bool
	}{
		{"extended", codes.OK, "fixture accepted", false},
		{"temporary outage", codes.Unavailable, "fixture outage", false},
		{"older server", codes.Unimplemented, "fixture unavailable", false},
		{"expiration turned off", codes.FailedPrecondition, "fixture policy", false},
		{"peer permission revoked", codes.PermissionDenied, "fixture denied", true},
		{"grant rejected", codes.Unauthenticated, "fixture rejected", true},
		{"peer deleted", codes.NotFound, "fixture deleted", true},
		{"grant already consumed", codes.Unauthenticated, "JWT already used", false},
	} {
		t.Run(tc.label, func(t *testing.T) {
			started := make(chan string, 1)
			finish := make(chan struct{})
			fixture := deviceAuthFixture{deadline: now.Add(time.Minute), extend: func(ctx context.Context, token string) error {
				started <- token
				select {
				case <-finish:
					err := status.Error(tc.status, tc.message)
					if err != nil {
						return fmt.Errorf("extend auth session on management: %w", err)
					}
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}}
			var renew deviceSessionRenewal
			defer renew.stop()
			freshCalls := 0
			issue := func() (sessionToken, error) { freshCalls++; return fresh, nil }
			if err := renew.start(t.Context(), fixture, grant, now, issue); err != nil {
				t.Fatal(err)
			}
			pending := renew.result
			if pending == nil || <-started != fresh.ID {
				t.Fatal("request did not use the freshly issued token type required by registration")
			}
			_ = renew.start(t.Context(), fixture, grant, now.Add(deviceAuthRetry), issue)
			if renew.result != pending || freshCalls != 1 {
				t.Fatal("allowed an overlapping extension")
			}
			close(finish)
			got := renew.complete(<-pending)
			if errors.Is(got, errReauthRequired) != tc.denied ||
				(tc.denied && accountError(got).Reason != "device_session_rejected") {
				t.Fatalf("wrong response to %s: %v", tc.status, got)
			}
			_ = renew.start(t.Context(), fixture, grant, now.Add(time.Second), issue)
			if renew.result != nil || freshCalls != 1 {
				t.Fatal("retried before the next permitted attempt")
			}
		})
	}
}

func TestDeviceSessionRenewalDiscardsPendingResultWhenDeviceCloses(t *testing.T) {
	now := time.Now()
	grant := sessionToken{Access: "directdesk-device-access", NativeSession: "local-account-renewal", Expires: now.Add(time.Hour)}
	started := make(chan struct{})
	fixture := deviceAuthFixture{deadline: now.Add(time.Minute), extend: func(ctx context.Context, _ string) error {
		close(started)
		<-ctx.Done()
		return status.Error(codes.PermissionDenied, "fixture late reply")
	}}
	var renew deviceSessionRenewal
	fresh := grant
	fresh.Access = "fresh-native-device-access"
	if err := renew.start(t.Context(), fixture, grant, now, func() (sessionToken, error) { return fresh, nil }); err != nil {
		t.Fatal(err)
	}
	oldResult := renew.result
	if oldResult == nil {
		t.Fatal("did not start extension for a renewable native account")
	}
	<-started
	renew.stop()
	if renew.result != nil || !renew.nextAttempt.IsZero() {
		t.Fatal("kept the previous device's pending state")
	}
	select {
	case <-oldResult:
	case <-time.After(time.Second):
		t.Fatal("did not cancel the old device's extension")
	}
}
