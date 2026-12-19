package main

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/netbirdio/netbird/client/internal/auth"
	"github.com/netbirdio/netbird/shared/management/client/common"
	"golang.org/x/oauth2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestPublishedScopesAndInteractiveConsent(t *testing.T) {
	for _, tc := range []struct {
		name, scope    string
		flag           common.LoginFlag
		disable        bool
		prompt, maxAge string
	}{
		{"login and consent", "openid offline_access email", common.LoginFlagPromptLogin, false, "login consent", ""},
		{"age and consent", "openid offline_access", common.LoginFlagMaxAge0, false, "consent", "0"},
		{"consent alone", "offline_access", common.LoginFlagPromptLogin, true, "consent", ""},
		{"unchanged login", "openid email", common.LoginFlagPromptLogin, false, "login", ""},
		{"unchanged age", "openid email", common.LoginFlagMaxAge0, false, "", "0"},
		{"scope not granted", "openid", common.LoginFlagPromptLogin, true, "", ""},
		{"scope must match", "foo_offline_access OFFLINE_ACCESS", common.LoginFlagPromptLogin, true, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &auth.PKCEAuthProviderConfig{ClientID: "test-client", AuthorizationEndpoint: "https://issuer.invalid/authorize", Audience: "fixture-api", Scope: tc.scope, LoginFlag: tc.flag, DisablePromptLogin: tc.disable}
			cfg := nativeOAuthConfig(p)
			cfg.RedirectURL = "http://localhost:53000"
			u, err := url.Parse(authorizationURL(&cfg, p, "test-state", "test-verifier"))
			if err != nil {
				t.Fatal("invalid URL")
			}
			q := u.Query()
			if q.Get("scope") != tc.scope || q.Get("prompt") != tc.prompt || len(q["prompt"]) > 1 || q.Get("max_age") != tc.maxAge || q.Get("audience") != p.Audience || q.Get("state") != "test-state" || q.Get("code_challenge_method") != "S256" || q.Get("redirect_uri") != cfg.RedirectURL {
				t.Fatal("published scope, interactive prompts, audience or PKCE parameters changed")
			}
		})
	}
}

func TestBrowserLoginScopesFollowAutoLogin(t *testing.T) {
	for _, tc := range []struct {
		name, published, want string
		remember              bool
		wantPrompt            string
	}{
		{"request missing renewal scope", "openid email", "openid email offline_access", true, "login consent"},
		{"retain one renewal scope", "openid offline_access email offline_access", "openid email offline_access", true, "login consent"},
		{"discard renewal scope for this login only", "openid offline_access email", "openid email", false, "login"},
		{"preserve shared profile when scope is absent", "openid email", "openid email", false, "login"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &auth.PKCEAuthProviderConfig{ClientID: "test-client", AuthorizationEndpoint: "https://issuer.invalid/authorize", Scope: tc.published, LoginFlag: common.LoginFlagPromptLogin}
			cfg := nativeOAuthConfig(p)
			published := cfg.Scopes
			cfg.Scopes = loginScopes(cfg.Scopes, tc.remember)
			u, err := url.Parse(authorizationURL(&cfg, p, "test-state", "test-verifier"))
			if err != nil {
				t.Fatal("invalid authorization URL")
			}
			if q := u.Query(); q.Get("scope") != tc.want || q.Get("prompt") != tc.wantPrompt {
				t.Fatal("browser permissions do not match the auto-login setting")
			}
			if strings.Join(published, " ") != tc.published {
				t.Fatal("changing login scopes mutated the service's published profile")
			}
		})
	}
}

func TestRenewViaLoopbackTokenEndpoint(t *testing.T) {
	jwtExpiry := time.Now().Add(90 * time.Minute).Truncate(time.Second)
	claims := `{"exp":` + strconv.FormatInt(jwtExpiry.Unix(), 10) + `}`
	jwt := "x." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".x"
	for _, tc := range []struct {
		name                string
		status              int
		reply               string
		useID               bool
		wantError           error
		wantRefresh, wantID string
	}{
		{"rotating", 200, `{"access_token":"new","token_type":"Bearer","expires_in":3600,"refresh_token":"rotated"}`, false, nil, "rotated", ""},
		{"not rotating", 200, `{"access_token":"new","token_type":"bearer","expires_in":3600}`, false, nil, "old-refresh", ""},
		{"registration identity", 200, `{"access_token":"new","id_token":"new-id","token_type":"Bearer","expires_in":3600}`, true, nil, "old-refresh", "new-id"},
		{"jwt fallback", 200, `{"access_token":"` + jwt + `","token_type":"Bearer"}`, false, nil, "old-refresh", ""},
		{"opaque fallback", 200, `{"access_token":"opaque-issued","token_type":"Bearer"}`, false, nil, "old-refresh", ""},
		{"expired on arrival", 200, `{"access_token":"x.eyJleHAiOjF9.x","token_type":"Bearer"}`, false, errOAuthProtocol, "", ""},
		{"expired claim with future lifetime", 200, `{"access_token":"x.eyJleHAiOjF9.x","token_type":"Bearer","expires_in":3600}`, false, errOAuthProtocol, "", ""},
		{"zero lifetime", 200, `{"access_token":"new","token_type":"Bearer","expires_in":0}`, false, errOAuthProtocol, "", ""},
		{"negative lifetime", 200, `{"access_token":"new","token_type":"Bearer","expires_in":-1}`, false, errOAuthProtocol, "", ""},
		{"missing registration token", 200, `{"access_token":"new","token_type":"Bearer","refresh_token":"must-not-return"}`, true, errOAuthProtocol, "", ""},
		{"missing access", 200, `{"token_type":"Bearer","refresh_token":"must-not-return"}`, false, errOAuthProtocol, "", ""},
		{"header control", 200, `{"access_token":"bad\nvalue","token_type":"Bearer"}`, false, errOAuthProtocol, "", ""},
		{"unsupported token type", 200, `{"access_token":"new","token_type":"MAC"}`, false, errOAuthProtocol, "", ""},
		{"revoked", 400, `{"error":"invalid_grant","error_description":"private issuer text"}`, false, errReauthRequired, "", ""},
		{"Dex revoked grant", 400, `{"error":"invalid_request","error_description":"Refresh token is invalid or has already been claimed by another client."}`, false, errReauthRequired, "", ""},
		{"Dex expired grant", 400, `{"error":"invalid_request","error_description":"Refresh token expired."}`, false, errReauthRequired, "", ""},
		{"other invalid request", 400, `{"error":"invalid_request","error_description":"private issuer text"}`, false, errOAuthProtocol, "", ""},
		{"needs interaction", 400, `{"error":"interaction_required"}`, false, errReauthRequired, "", ""},
		{"needs consent", 400, `{"error":"consent_required"}`, false, errReauthRequired, "", ""},
		{"throttled", 429, `{"error":"invalid_grant"}`, false, errTemporarilyUnavailable, "", ""},
		{"service down", 503, "private issuer text", false, errTemporarilyUnavailable, "", ""},
		{"retryable OAuth code", 400, `{"error":"temporarily_unavailable"}`, false, errTemporarilyUnavailable, "", ""},
		{"client rejected", 401, `{"error":"invalid_client","error_description":"private issuer text"}`, false, errOAuthProtocol, "", ""},
		{"unexpected response", 400, `{"error":"unknown_private_name"}`, false, errOAuthProtocol, "", ""},
		{"wrong endpoint", 404, `{"error":"invalid_grant"}`, false, errOAuthProtocol, "", ""},
		{"malformed reply", 200, "private issuer text", false, errOAuthProtocol, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.Method != http.MethodPost || r.URL.Path != "/token" || r.ParseForm() != nil || r.PostForm.Get("grant_type") != "refresh_token" || r.PostForm.Get("refresh_token") != "old-refresh" || r.PostForm.Get("client_id") != "test-client" || r.PostForm.Has("scope") || r.PostForm.Has("prompt") {
					t.Error("invalid grant or unexpected refresh permissions")
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.reply)
			}))
			defer server.Close()
			ctx := context.WithValue(t.Context(), oauth2.HTTPClient, server.Client())
			old := sessionToken{Access: "old", ID: "old-id", Refresh: "old-refresh", Owner: "verified-owner", Expires: time.Now().Add(-time.Minute), UseID: tc.useID}
			p := &auth.PKCEAuthProviderConfig{ClientID: "test-client", TokenEndpoint: server.URL + "/token", UseIDToken: tc.useID}
			before := time.Now()
			got, err := exchangeRefresh(ctx, old, func(context.Context) (*auth.PKCEAuthProviderConfig, error) { return p, nil })
			if calls.Load() != 1 {
				t.Fatal("rotating grant submitted more than once or never submitted")
			}
			if tc.wantError != nil {
				if !errors.Is(err, tc.wantError) || err.Error() != tc.wantError.Error() || got != old {
					t.Fatal("failed refresh leaked, changed credentials or lost error classification")
				}
				return
			}
			if err != nil || got.Owner != old.Owner || got.UseID != old.UseID || got.Refresh != tc.wantRefresh || got.ID != tc.wantID || got.Access == old.Access || !got.Expires.After(before) {
				t.Fatal("renewed session did not preserve owner, new credentials or lifetime")
			}
			switch tc.name {
			case "jwt fallback":
				if !got.Expires.Equal(jwtExpiry) {
					t.Fatal("JWT expiry fallback lost")
				}
			case "opaque fallback":
				if got.Expires.Before(before.Add(10*time.Minute)) || got.Expires.After(time.Now().Add(10*time.Minute)) {
					t.Fatal("opaque retry schedule lost")
				}
			default:
				if got.Expires.Before(before.Add(time.Hour-time.Second)) || got.Expires.After(time.Now().Add(time.Hour+time.Second)) {
					t.Fatal("issuer lifetime changed")
				}
			}
		})
	}
}

func TestShortCloudGrantDoesNotRenewAtEveryDirectoryPoll(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		for _, tc := range []struct {
			lifetime, lead time.Duration
		}{{40 * time.Second, 10 * time.Second}, {2 * time.Minute, 30 * time.Second}, {time.Hour, time.Minute}} {
			expiry := now.Add(tc.lifetime)
			session, err := updatedSession(sessionToken{}, &oauth2.Token{
				TokenType: "Bearer", AccessToken: "access", RefreshToken: "refresh", Expiry: expiry,
			})
			if err != nil {
				t.Fatal(err)
			}
			due := expiry.Add(-tc.lead)
			if session.renewalDue(now) || session.renewalDue(due.Add(-time.Nanosecond)) || !session.renewalDue(due) {
				t.Fatalf("unexpected refresh window for %s grant", tc.lifetime)
			}
			session.Refresh = ""
			if session.renewalDue(due) || !session.renewalDue(expiry) {
				t.Fatal("short login without a grant must use the issuer expiry")
			}
		}
	})
}

func TestShortGrantCanWakeBetweenDirectoryChecks(t *testing.T) {
	start := time.Unix(4000, 0)
	tok := sessionToken{ReceivedAt: start, Expires: start.Add(22 * time.Second), Refresh: "fixture"}
	first, second := start.Add(15*time.Second), start.Add(30*time.Second)
	if !tok.nextDirectoryCheck(start, first).Equal(first) {
		t.Fatal("short grant disturbed the first directory check")
	}
	wake := start.Add(16500 * time.Millisecond)
	if !tok.nextDirectoryCheck(first, second).Equal(wake) || !tok.renewalDue(wake) {
		t.Fatal("regular poll would miss the issuer expiry")
	}
	if got := tok.nextDirectoryCheck(wake, second); !got.Equal(second) {
		t.Fatal("an unchanged grant triggered an immediate repeat")
	}
	// A directory poll one second before expiry is too late for a slow exchange.
	tok.Expires = start.Add(16 * time.Second)
	if got := tok.nextDirectoryCheck(start, first); !got.Equal(start.Add(12 * time.Second)) {
		t.Fatalf("scheduled at %v; want the issuer-derived renewal margin at 12s", got.Sub(start))
	}
	tok.Refresh = ""
	if !tok.nextDirectoryCheck(start, first).Equal(first) || !tok.nextDirectoryCheck(first, second).Equal(second) {
		t.Fatal("a login without a renewal grant triggered a refresh wake")
	}
}

func TestRenewBoundaryAndPublicMetadataErrors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tok := sessionToken{Access: "cached", Owner: "owner", Refresh: "fixture-grant", Expires: time.Now().Add(time.Minute + time.Nanosecond)}
		unused := func(context.Context) (*auth.PKCEAuthProviderConfig, error) {
			t.Fatal("unexpected call to metadata")
			return nil, nil
		}
		if !reusableCloudAccess(tok) {
			t.Fatal("valid unexpired cached grant was not reused")
		}
		time.Sleep(time.Nanosecond)
		if reusableCloudAccess(tok) {
			t.Fatal("early renewal boundary ignored")
		}
		tok.Refresh = ""
		if !reusableCloudAccess(tok) {
			t.Fatal("limited login lost its final minute")
		}
		time.Sleep(time.Minute)
		if reusableCloudAccess(tok) {
			t.Fatal("limited login was reusable at expiry")
		}
		if got, err := exchangeRefresh(t.Context(), tok, unused); !errors.Is(err, errReauthRequired) || tok != got {
			t.Fatal("expiry without refresh did not request sign-in")
		}
	})
	for _, tc := range []struct{ failure, expected error }{
		{context.Canceled, errLoginCanceled},
		{context.DeadlineExceeded, errTemporarilyUnavailable},
		{&net.DNSError{IsTemporary: true}, errTemporarilyUnavailable},
		{&net.DNSError{IsNotFound: true}, errTemporarilyUnavailable},
		{status.Error(codes.Unavailable, "fixture service unavailable"), errTemporarilyUnavailable},
		{status.Error(codes.Unavailable, "transport: authentication handshake failed: tls: failed to verify certificate"), errOAuthProtocol},
		{errors.New("private issuer message"), errOAuthProtocol},
	} {
		old := sessionToken{Owner: "owner", Access: "old", Refresh: "refresh"}
		got, err := exchangeRefresh(t.Context(), old, func(context.Context) (*auth.PKCEAuthProviderConfig, error) { return nil, tc.failure })
		if got != old || !errors.Is(err, tc.expected) || strings.Contains(err.Error(), "private") {
			t.Fatal("metadata failure exposed detail or misclassified the grant")
		}
	}
	if isTemporaryNetworkError(nil) || isTemporaryNetworkError(context.Canceled) {
		t.Fatal("nil or cancelled call misclassified")
	}
}
