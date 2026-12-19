package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/netbirdio/netbird/client/embed"
	"github.com/netbirdio/netbird/client/internal/auth"
)

func TestDirectoryRotationWaitsForConfirmedOwner(t *testing.T) {
	for _, test := range []struct {
		name          string
		rejectOld     bool
		differentUser bool
	}{
		{name: "rotation survives temporary owner lookup"},
		{name: "different owner ends the existing connection", differentUser: true},
		{name: "explicit old bearer rejection does not delay disconnect", rejectOld: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("LOCALAPPDATA", t.TempDir())
			before := sessionToken{Owner: "fixture-owner", Access: "old-access", Refresh: "old-grant",
				Expires: time.Now().Add(30 * time.Second)}
			if test.rejectOld {
				before.Expires = time.Now().Add(time.Hour)
			}
			if err := saveSession(before); err != nil {
				t.Fatal(err)
			}
			oldClient := cloudHTTP
			t.Cleanup(func() { cloudHTTP = oldClient })
			exchanges, checks := 0, 0
			cloudHTTP = &http.Client{Transport: tokenTransport(func(req *http.Request) (*http.Response, error) {
				status, body := http.StatusOK, "{}"
				switch {
				case req.Method == http.MethodPost && req.URL.Host == "issuer.invalid" && req.URL.Path == "/token":
					exchanges++
					if req.ParseForm() != nil || req.PostForm.Get("refresh_token") != "old-grant" || exchanges != 1 {
						t.Fatal("unexpected or repeated refresh exchange")
					}
					body = "{\"access_token\":\"fresh-access\",\"refresh_token\":\"fresh-grant\",\"expires_in\":3600,\"token_type\":\"Bearer\"}"
				case req.URL.Path == "/api/users/current" && req.Header.Get("Authorization") == "Bearer fresh-access":
					checks++
					switch {
					case checks <= 2:
						status = http.StatusServiceUnavailable
					case test.differentUser:
						body = "{\"id\":\"different-owner\"}"
					default:
						body = "{\"id\":\"fixture-owner\"}"
					}
				case test.rejectOld && req.URL.Path == "/api/peers" && req.Header.Get("Authorization") == "Bearer old-access":
					status = http.StatusUnauthorized
				default:
					t.Fatal("device directory accessed before the renewed owner was verified")
				}
				return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}},
					Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			getProvider := func() *cloudRefresh {
				return &cloudRefresh{getProvider: func(_ context.Context) (*auth.PKCEAuthProviderConfig, error) {
					return &auth.PKCEAuthProviderConfig{ClientID: "fixture", TokenEndpoint: "https://issuer.invalid/token"}, nil
				}}
			}
			f := directoryTestStream()
			defer f.Close()
			l := link{ctx: t.Context(), client: new(embed.Client), token: before, validUntil: time.Now().Add(12 * time.Second),
				viewers: map[string]controllerSession{"previous-viewer": {forwarder: f}}, emit: func(response) {}}
			defer l.endDirectoryGrace(false)
			err := l.refreshDirectory(getProvider(), false)
			saved, readErr := readSession()
			if readErr != nil || saved.Refresh != "fresh-grant" || l.pendingRenewal == nil ||
				l.token != before || exchanges != 1 || checks != 1 {
				t.Fatal("rotation changed the active grant or lost the newly saved grant")
			}
			if test.rejectOld {
				if errors.Is(err, errDirectoryDeferred) || f.ctx.Err() == nil {
					t.Fatal("explicit access rejection permitted grace")
				}
				return
			}
			if !errors.Is(err, errDirectoryDeferred) || f.ctx.Err() != nil || l.directoryGrace == nil {
				t.Fatal("temporary owner lookup interrupted a still-authorized connection")
			}
			if e := l.refreshDirectory(getProvider(), false); !errors.Is(e, errDirectoryDeferred) || exchanges != 1 ||
				checks != 2 || l.token != before {
				t.Fatal("a repeated owner lookup outage adopted an unverified grant or repeated the exchange")
			}
			if test.differentUser {
				err = l.refreshDirectory(getProvider(), false)
				if err == nil || l.pendingRenewal != nil || f.ctx.Err() == nil || exchanges != 1 || checks != 3 {
					t.Fatal("mismatched new owner was not rejected and disconnected")
				}
				return
			}
			l.setAutoLogin(false)
			l.setAutoLogin(true)
			saved, readErr = readSession()
			if readErr != nil || l.sessionOnly || saved.Refresh != "fresh-grant" {
				t.Fatal("toggling auto-login restored the already-consumed refresh grant")
			}
			if err := l.advanceDirectorySession(getProvider(), directoryRenewalNormal); err != nil || l.token.Owner != saved.Owner ||
				l.token.Refresh != saved.Refresh || l.token.Access != saved.Access || !l.token.Expires.Equal(saved.Expires) ||
				l.pendingRenewal != nil || f.ctx.Err() != nil || exchanges != 1 || checks != 3 {
				t.Fatalf("owner retry did not adopt the confirmed grant without a second exchange: %v", err)
			}
		})
	}
}

func TestExpiredDirectoryRotationUsesLatestRefreshGrant(t *testing.T) {
	t.Setenv("LOCALAPPDATA", t.TempDir())
	oldClient := cloudHTTP
	t.Cleanup(func() { cloudHTTP = oldClient })
	now := time.Now()
	old := sessionToken{Owner: "owner", Access: "old-access", Refresh: "old-grant", Expires: now.Add(time.Minute)}
	pending := sessionToken{Owner: old.Owner, Access: "pending-access", Refresh: "pending-grant", Expires: now.Add(-time.Second)}
	if err := saveSession(pending); err != nil {
		t.Fatal(err)
	}
	var exchanges, ownerReads int
	cloudHTTP = &http.Client{Transport: tokenTransport(func(req *http.Request) (*http.Response, error) {
		status, body := http.StatusOK, `{"id":"owner"}`
		switch {
		case req.Method == http.MethodPost && req.URL.Host == "issuer.invalid" && req.URL.Path == "/token":
			exchanges++
			if req.ParseForm() != nil || req.PostForm.Get("refresh_token") != pending.Refresh {
				t.Fatal("did not use the most recently rotated grant")
			}
			if exchanges == 1 {
				status, body = http.StatusServiceUnavailable, `{}`
			} else {
				body = `{"access_token":"verified-next","refresh_token":"next-grant","expires_in":3600,"token_type":"Bearer"}`
			}
		case req.URL.Path == "/api/users/current" && req.Header.Get("Authorization") == "Bearer verified-next":
			ownerReads++
			if ownerReads == 1 {
				status, body = http.StatusServiceUnavailable, `{}`
			}
		default:
			t.Fatal("used expired or unverified credentials for a directory operation")
		}
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	getProvider := func() *cloudRefresh {
		return &cloudRefresh{getProvider: func(context.Context) (*auth.PKCEAuthProviderConfig, error) {
			return &auth.PKCEAuthProviderConfig{ClientID: "fixture", TokenEndpoint: "https://issuer.invalid/token"}, nil
		}}
	}
	l := link{ctx: t.Context(), token: old, pendingRenewal: &pending}
	if err := l.advanceDirectorySession(getProvider(), directoryRenewalNormal); !errors.Is(err, errDirectoryReadUnavailable) ||
		l.token != old || l.pendingRenewal == nil || *l.pendingRenewal != pending || exchanges != 1 || ownerReads != 0 {
		t.Fatal("an issuer outage lost the latest grant or changed the live owner")
	}
	if err := l.advanceDirectorySession(getProvider(), directoryRenewalNormal); !errors.Is(err, errDirectoryReadUnavailable) ||
		l.token != old || l.pendingRenewal == nil || l.pendingRenewal.Refresh != "next-grant" || exchanges != 2 || ownerReads != 1 {
		t.Fatal("successful rotation did not stay pending during owner lookup outage")
	}
	saved, err := readSession()
	if err != nil || saved.Owner != old.Owner || saved.Refresh != "next-grant" {
		t.Fatal("did not persist the protected replacement grant with its expected owner")
	}
	if err := l.advanceDirectorySession(getProvider(), directoryRenewalNormal); err != nil || l.token.Owner != old.Owner ||
		l.token.Access != "verified-next" || l.pendingRenewal != nil || exchanges != 2 || ownerReads != 2 {
		t.Fatal("a reachable directory did not complete rotation with the already renewed grant")
	}
}

func TestDeviceRenewalExchangesStillValidAccountGrant(t *testing.T) {
	t.Setenv("LOCALAPPDATA", t.TempDir())
	oldClient := cloudHTTP
	t.Cleanup(func() { cloudHTTP = oldClient })
	before := sessionToken{Owner: "known-owner", Access: "already-used-registration", Refresh: "saved-grant", Expires: time.Now().Add(time.Hour)}
	var exchanges, ownerReads int
	cloudHTTP = &http.Client{Transport: tokenTransport(func(req *http.Request) (*http.Response, error) {
		var body string
		switch {
		case req.Method == http.MethodPost && req.URL.Host == "issuer.invalid" && req.URL.Path == "/token":
			exchanges++
			if req.ParseForm() != nil || req.PostForm.Get("refresh_token") != before.Refresh {
				t.Fatal("device renewal did not use the current account's refresh grant")
			}
			body = `{"access_token":"fresh-device-access","refresh_token":"fresh-grant","expires_in":3600,"token_type":"Bearer"}`
		case req.URL.Path == "/api/users/current" && req.Header.Get("Authorization") == "Bearer fresh-device-access":
			ownerReads++
			body = `{"id":"known-owner"}`
		default:
			t.Fatal("device renewal reused the old registration token")
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	refresh := &cloudRefresh{getProvider: func(context.Context) (*auth.PKCEAuthProviderConfig, error) {
		return &auth.PKCEAuthProviderConfig{ClientID: "fixture", TokenEndpoint: "https://issuer.invalid/token"}, nil
	}}
	l := link{ctx: t.Context(), token: before}
	if !reusableCloudAccess(before) || l.advanceDirectorySession(refresh, directoryRenewalDevice) != nil ||
		exchanges != 1 || ownerReads != 1 || !refresh.attempted || l.token.Owner != before.Owner || l.token.Access == before.Access {
		t.Fatal("did not exchange and verify an unused registration credential for a still-authorized account")
	}
	saved, err := readSession()
	if err != nil || saved.Access != l.token.Access || saved.Refresh != "fresh-grant" || saved.Owner != l.token.Owner {
		t.Fatal("fresh verified grant was not preserved for the next restart")
	}
}
