package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/netbirdio/netbird/client/internal/auth"
)

func TestLimitedLoginRunsUntilIssuerExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		session := sessionToken{Owner: "fixture-owner", Access: recoveryAccess, Expires: time.Now().Add(30 * time.Second)}
		recoveryCloud(t, http.StatusOK, `{"id":"fixture-owner"}`)
		l := link{ctx: t.Context(), sessionOnly: true}
		if _, err := l.checkedSession(session, &cloudRefresh{}, false); err != nil {
			t.Fatal("a still-valid short login could not be verified")
		}
		if _, err := l.checkedSession(session, &cloudRefresh{}, true); !errors.Is(err, errReauthRequired) {
			t.Fatal("a server rejection must take effect before the scheduled expiration")
		}
		time.Sleep(30 * time.Second)
		if _, err := l.checkedSession(session, &cloudRefresh{}, false); !errors.Is(err, errReauthRequired) {
			t.Fatal("an expired short login cannot be locally extended")
		}
	})
}

func TestTrustedLoginAcrossSixMonths(t *testing.T) {
	t.Setenv("LOCALAPPDATA", t.TempDir())
	synctest.Test(t, func(t *testing.T) {
		const days = 183
		issued := func(kind string, n int) string { return fmt.Sprintf("%s-%d", kind, n) }
		counter, ownerChecks := 0, 0
		revoked := false
		originalHTTP := cloudHTTP
		defer func() { cloudHTTP = originalHTTP }()
		cloudHTTP = &http.Client{Transport: tokenTransport(func(r *http.Request) (*http.Response, error) {
			status := http.StatusOK
			var body string
			switch {
			case r.Method == "POST" && r.URL.String() == "https://issuer.invalid/token":
				if r.ParseForm() != nil || r.Form.Get("grant_type") != "refresh_token" || r.Form.Get("refresh_token") != issued("grant", counter) {
					t.Fatal("client reused an old grant or tried to sign in again")
				}
				if revoked {
					status, body = http.StatusBadRequest, `{"error":"invalid_grant"}`
					break
				}
				counter++
				body = fmt.Sprintf(`{"token_type":"Bearer","access_token":%q,"refresh_token":%q,"expires_in":86400}`, issued("access", counter), issued("grant", counter))
			case r.Method == "GET" && r.URL.Path == "/api/users/current":
				if r.Header.Get("Authorization") != "Bearer "+issued("access", counter) {
					t.Fatal("owner checked with a superseded access token")
				}
				ownerChecks++
				body = `{"id":"fixture-owner"}`
			default:
				t.Fatal("unexpected account operation")
			}
			return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
		})}
		metadata := func(context.Context) (*auth.PKCEAuthProviderConfig, error) {
			return &auth.PKCEAuthProviderConfig{ClientID: "fixture", TokenEndpoint: "https://issuer.invalid/token"}, nil
		}
		s := sessionToken{Owner: "fixture-owner", Access: issued("access", 0), Refresh: issued("grant", 0), Expires: time.Now().Add(24 * time.Hour)}
		for day := 1; day <= days; day++ {
			time.Sleep(24 * time.Hour)
			l := link{ctx: t.Context()}
			next, err := l.checkedSession(s, &cloudRefresh{getProvider: metadata}, false)
			if err != nil || next.Refresh != issued("grant", day) {
				t.Fatalf("rotation failed on virtual day %d", day)
			}
			s, err = readSession()
			if err != nil || s.Refresh != next.Refresh || s.Access != next.Access || s.Owner != "fixture-owner" || !s.Expires.Equal(next.Expires) {
				t.Fatalf("saved rotation could not be reopened on virtual day %d", day)
			}
		}
		if counter != days || ownerChecks != days {
			t.Fatalf("observed %d rotations and %d owner checks", counter, ownerChecks)
		}
		time.Sleep(30 * 24 * time.Hour)
		l := link{ctx: t.Context()}
		next, err := l.checkedSession(s, &cloudRefresh{getProvider: metadata}, false)
		if err != nil || counter != days+1 || ownerChecks != days+1 {
			t.Fatal("resume failed after a virtual month offline with an unrevoked grant")
		}
		revoked = true
		if _, err := l.checkedSession(next, &cloudRefresh{getProvider: metadata}, true); !errors.Is(err, errReauthRequired) {
			t.Fatal("the issuer's revocation did not require a new login")
		}
		t.Logf("%d virtual daily rotations, one after 30 offline days, %d verified owner checks, revocation required reauthentication", days, ownerChecks)
	})
}

// Both the issuer and management responses come from an in-memory transport.
// Only synthetic sessions inside the test's Windows user-data directory are touched.
func TestCloudDirectoryRefreshOn401(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		first, grant, owner, second int
		ownerID                     string
		noGrant, startup            bool
		wantCode                    string
		posts, peerGets             int
		rotated                     bool
	}{
		{name: "peer_401_rechecks_owner_retries_peers", first: 401, grant: 200, owner: 200, ownerID: "fixture-owner", second: 200, posts: 1, peerGets: 2, rotated: true},
		{name: "startup_owner_401_then_peers", startup: true, first: 401, grant: 200, owner: 200, ownerID: "fixture-owner", second: 200, posts: 1, peerGets: 1, rotated: true},
		{name: "startup_and_peers_both_rejected", startup: true, first: 401, grant: 200, owner: 200, ownerID: "fixture-owner", second: 401, posts: 1, peerGets: 1, wantCode: "temporarily_unavailable", rotated: true},
		{name: "peers_reject_new_access", first: 401, grant: 200, owner: 200, ownerID: "fixture-owner", second: 401, posts: 1, peerGets: 2, wantCode: "temporarily_unavailable", rotated: true},
		{name: "renewed_owner_differs", first: 401, grant: 200, owner: 200, ownerID: "different-owner", posts: 1, peerGets: 1, wantCode: "denied"},
		{name: "fresh_owner_401", first: 401, grant: 200, owner: 401, posts: 1, peerGets: 1, wantCode: "temporarily_unavailable", rotated: true},
		{name: "fresh_owner_403", first: 401, grant: 200, owner: 403, posts: 1, peerGets: 1, wantCode: "temporarily_unavailable", rotated: true},
		{name: "issuer_rejects_grant", first: 401, grant: 400, posts: 1, peerGets: 1, wantCode: "reauth_required"},
		{name: "no_grant", first: 401, noGrant: true, peerGets: 1, wantCode: "reauth_required"},
		{name: "forbidden", first: 403, peerGets: 1, wantCode: "temporarily_unavailable"},
		{name: "service_unavailable", first: 503, peerGets: 1, wantCode: "temporarily_unavailable"},
		{name: "directory_request_timeout", first: 408, peerGets: 1, wantCode: "temporarily_unavailable"},
		{name: "owner_timeout_before_refresh", startup: true, first: 408, wantCode: "temporarily_unavailable"},
		{name: "owner_timeout_after_rotation", first: 401, grant: 200, owner: 408, posts: 1, peerGets: 1, wantCode: "temporarily_unavailable", rotated: true},
		{name: "network_timeout", first: -1, peerGets: 1, wantCode: "temporarily_unavailable"},
		{name: "startup_owner_forbidden", startup: true, first: 403, wantCode: "temporarily_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old, _, _ := recoverySessions(t)
			old.Expires = time.Now().Add(time.Hour).UTC()
			if tc.noGrant {
				old.Refresh = ""
			}
			if err := saveSession(old); err != nil {
				t.Fatal(err)
			}
			prevHTTP := cloudHTTP
			t.Cleanup(func() { cloudHTTP = prevHTTP })
			posts, peers, ownerCalls := 0, 0, 0
			cloudHTTP = &http.Client{Transport: tokenTransport(func(r *http.Request) (*http.Response, error) {
				var status int
				body := "{}"
				switch r.URL.Path {
				case "/token":
					posts++
					if r.URL.Host != "fixture.invalid" || r.Method != "POST" || r.ParseForm() != nil || r.PostForm.Get("refresh_token") != old.Refresh {
						t.Fatal("unexpected OAuth request")
					}
					status = tc.grant
					body = `{"error":"invalid_grant"}`
					if status == 200 {
						body = `{"access_token":"fresh","id_token":"new-id","refresh_token":"rotated","expires_in":3600,"token_type":"Bearer"}`
					}
				case "/api/users/current":
					ownerCalls++
					if r.Header.Get("Authorization") == "Bearer "+old.Access && tc.startup && ownerCalls == 1 {
						status = tc.first
					} else {
						if r.Header.Get("Authorization") != "Bearer fresh" {
							t.Fatal("owner check used unexpected access")
						}
						status = tc.owner
						body = `{"id":"` + tc.ownerID + `"}`
					}
				case "/api/peers":
					peers++
					if r.Header.Get("Authorization") == "Bearer "+old.Access && !tc.startup && peers == 1 {
						status = tc.first
					} else {
						if r.Header.Get("Authorization") != "Bearer fresh" || ownerCalls == 0 {
							t.Fatal("peers requested before fresh owner confirmation")
						}
						status = tc.second
					}
					body = `[{"id":"fixture-peer"}]`
				default:
					t.Fatal("unexpected request path")
				}
				if status == 0 {
					t.Fatal("unexpected fixture request")
				}
				if status == -1 {
					return nil, &net.DNSError{Name: "fixture.invalid", IsTimeout: true}
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": {"application/json"}}}, nil
			})}
			refresh := cloudRefresh{getProvider: func(context.Context) (*auth.PKCEAuthProviderConfig, error) {
				return &auth.PKCEAuthProviderConfig{ClientID: "fixture-client", TokenEndpoint: "https://fixture.invalid/token"}, nil
			}}
			l := &link{ctx: t.Context(), token: old}
			var err error
			if tc.startup {
				l.token, err = l.checkedSession(old, &refresh, false)
			}
			var list []directoryPeer
			if err == nil {
				list, err = l.directoryPeers(&refresh)
			}
			if tc.wantCode == "" {
				if err != nil || len(list) != 1 {
					t.Fatalf("directory did not recover: %v", err)
				}
			} else {
				if err == nil || len(list) != 0 {
					t.Fatal("unauthorized directory exposed")
				}
				if tc.wantCode == "denied" {
					if errors.Is(err, errReauthRequired) || errors.Is(err, errTemporarilyUnavailable) {
						t.Fatal("unexpected denial classification")
					}
				} else {
					reply := accountError(err)
					if reply.Code != tc.wantCode || (reply.Reason == "no_refresh_grant") != tc.noGrant {
						t.Fatalf("unexpected directory failure: code %q, reason %q", reply.Code, reply.Reason)
					}
				}
			}
			if posts != tc.posts || peers != tc.peerGets {
				t.Fatalf("grant exchanges=%d, peer GETs=%d", posts, peers)
			}
			saved, err := readSession()
			if err != nil || saved.Owner != old.Owner {
				t.Fatal("could not recover same owner's protected session")
			}
			if tc.rotated {
				if saved.Refresh != "rotated" || saved.Access != "fresh" {
					t.Fatal("renewed session was not recoverable on reopen")
				}
			} else if saved != old {
				t.Fatal("denial changed protected session")
			}
			if tc.rotated {
				checkNextCloudResume(t, saved, refresh.getProvider)
			}
		})
	}
}

func checkNextCloudResume(t *testing.T, saved sessionToken, get func(context.Context) (*auth.PKCEAuthProviderConfig, error)) {
	t.Helper()
	exchanges := 0
	cloudHTTP = &http.Client{Transport: tokenTransport(func(r *http.Request) (*http.Response, error) {
		status, body := 200, "{}"
		switch {
		case r.URL.Path == "/api/users/current" && r.Header.Get("Authorization") == "Bearer fresh":
			status = 401
		case r.URL.Path == "/token":
			exchanges++
			if r.ParseForm() != nil || r.PostForm.Get("refresh_token") != "rotated" {
				t.Fatal("reopened session did not redeem the rotated grant")
			}
			body = `{"access_token":"next-access","id_token":"next-id","refresh_token":"next-refresh","expires_in":3600,"token_type":"Bearer"}`
		case r.URL.Path == "/api/users/current" && r.Header.Get("Authorization") == "Bearer next-access":
			body = `{"id":"fixture-owner"}`
		default:
			t.Fatal("unexpected reopened-session request")
		}
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	reopened := &link{ctx: t.Context()}
	_, err := reopened.checkedSession(saved, &cloudRefresh{getProvider: get}, false)
	disk, readErr := readSession()
	if err != nil || readErr != nil || exchanges != 1 || disk.Owner != saved.Owner || disk.Refresh != "next-refresh" {
		t.Fatal("reopened session did not verify the owner and store the next grant")
	}
}

func TestStartupUsesSavedGrantAfterDirectory401(t *testing.T) {
	t.Setenv("LOCALAPPDATA", t.TempDir())
	initial := sessionToken{Owner: "same-owner", Access: "stale", Refresh: "synthetic-refresh", Expires: time.Now().Add(time.Hour).UTC()}
	if err := saveSession(initial); err != nil {
		t.Fatal(err)
	}
	savedClient := cloudHTTP
	defer func() { cloudHTTP = savedClient }()
	var requests []string
	cloudHTTP = &http.Client{Transport: tokenTransport(func(req *http.Request) (*http.Response, error) {
		var status int
		var text string
		requests = append(requests, req.URL.Path)
		switch {
		case req.URL.Path == "/api/users/current" && req.Header.Get("Authorization") == "Bearer stale":
			status = 401
			text = "{}"
		case req.URL.Host == "issuer.invalid" && req.URL.Path == "/token" && req.Method == "POST":
			if req.ParseForm() != nil || req.PostForm.Get("refresh_token") != "synthetic-refresh" {
				t.Fatal("Wrong grant")
			}
			status = 200
			text = `{"access_token":"renewed","refresh_token":"rotated","expires_in":3600,"token_type":"Bearer"}`
		case req.URL.Path == "/api/users/current" && req.Header.Get("Authorization") == "Bearer renewed":
			status = 503
			text = "{}" // Stop before network enrollment and preserve the rotated grant.
		default:
			t.Fatal("Unexpected HTTP fixture path")
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(text)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
	})}
	l := &link{ctx: t.Context()}
	refresh := &cloudRefresh{getProvider: func(context.Context) (*auth.PKCEAuthProviderConfig, error) {
		return &auth.PKCEAuthProviderConfig{ClientID: "synthetic-client", TokenEndpoint: "https://issuer.invalid/token"}, nil
	}}
	err := l.join(command{Op: "resume"}, refresh)
	restored, readErr := readSession()
	if !errors.Is(err, errTemporarilyUnavailable) || readErr != nil || restored.Refresh != "rotated" || strings.Join(requests, ",") != "/api/users/current,/token,/api/users/current" {
		t.Fatalf("resume result %v; request paths %v; rotated grant retained %t", err, requests, restored.Refresh == "rotated")
	}
}
