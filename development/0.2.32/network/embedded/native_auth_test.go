package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const fixtureNativeFlow = "5a02481e-4673-4be3-b25e-4109c8b2883a"
const fixtureNativeSubject = "64861ea2-4897-4f3c-86a1-000000952b18"
const fixtureNativeSession = "fixture-only-session"

func fixtureNativeDeployment(t *testing.T, handler http.Handler) *nativeDeployment {
	t.Helper()
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	d, err := newNativeDeployment(server.URL, server.URL+"/identity")
	if err != nil {
		t.Fatal(err)
	}
	d.http.Transport = server.Client().Transport
	return d
}

func fixtureNativeJWT(issuer, subject string, exp time.Time) string {
	enc := base64.RawURLEncoding.EncodeToString
	claims, _ := json.Marshal(map[string]any{"iss": issuer + "/", "sub": subject, "exp": exp.Unix(), "aud": "management-test"})
	// Signature validation belongs to management; these are wire-format fixtures.
	return enc([]byte(`{"alg":"RS256"}`)) + "." + enc(claims) + "." + enc([]byte("synthetic"))
}

func fixtureNativeLoginForm(action string) map[string]any {
	return map[string]any{"id": fixtureNativeFlow, "type": "api", "ui": map[string]any{
		"method": "POST", "action": action, "nodes": []any{map[string]any{"group": "password", "attributes": map[string]any{"type": "password", "name": "password"}}},
	}}
}

func TestNativeLoginRefreshAndLogout(t *testing.T) {
	var requests []string
	var mu sync.Mutex
	active := true
	issued := 0
	var d *nativeDeployment
	d = fixtureNativeDeployment(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		requests = append(requests, r.Method+" "+r.URL.RequestURI())
		if r.URL.Path != "/identity/sessions/whoami" && r.Header.Get("X-Session-Token") != "" {
			t.Error("native session sent on wrong route")
		}
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Error("unexpected credential transport")
		}
		switch r.URL.Path {
		case "/identity/self-service/login/api":
			json.NewEncoder(w).Encode(fixtureNativeLoginForm(d.IdentityURL + "/self-service/login?flow=" + fixtureNativeFlow))
		case "/identity/self-service/login":
			var v map[string]string
			if err := json.NewDecoder(r.Body).Decode(&v); err != nil || len(v) != 3 || v["method"] != "password" || v["identifier"] != "fixture" || v["password"] != "fixture-secret" {
				t.Error("incorrect form")
			}
			json.NewEncoder(w).Encode(map[string]any{"session_token": fixtureNativeSession, "session": map[string]any{"active": true, "identity": map[string]string{"id": fixtureNativeSubject}}})
		case "/identity/sessions/whoami":
			if r.Header.Get("X-Session-Token") != fixtureNativeSession || r.URL.Query().Get("tokenize_as") != nativeTemplate {
				t.Error("missing native session or wrong template")
			}
			if !active {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			issued++
			until := time.Now().Add(time.Duration(issued) * time.Minute)
			json.NewEncoder(w).Encode(map[string]any{"active": true, "identity": map[string]string{"id": fixtureNativeSubject}, "tokenized": fixtureNativeJWT(d.IdentityURL, fixtureNativeSubject, until), "expires_at": until.Add(time.Hour)})
		case "/identity/self-service/logout/api":
			var v map[string]string
			if json.NewDecoder(r.Body).Decode(&v) != nil || len(v) != 1 || v["session_token"] != fixtureNativeSession {
				t.Error("incorrect revocation")
			}
			active = false
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Error("unknown route")
			http.NotFound(w, r)
		}
	}))
	ctx := t.Context()
	first, err := d.Login(ctx, "fixture", "fixture-secret")
	if err != nil || first.Access == "" || first.Session != fixtureNativeSession || first.Subject != fixtureNativeSubject || !first.Expires.After(time.Now()) {
		t.Fatalf("login contract failed: %v", err)
	}
	next, err := d.Refresh(ctx, first.Session)
	if err != nil || first.Access == next.Access || first.Session != next.Session || first.Subject != next.Subject {
		t.Fatalf("refresh contract failed: %v", err)
	}
	if err := d.Logout(ctx, first.Session); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Refresh(ctx, first.Session); !errors.Is(err, errNativeExpired) {
		t.Fatal("revoked session was accepted")
	}
	expected := "GET /identity/self-service/login/api\nPOST /identity/self-service/login?flow=" + fixtureNativeFlow +
		"\nGET /identity/sessions/whoami?tokenize_as=desktop\nGET /identity/sessions/whoami?tokenize_as=desktop\nDELETE /identity/self-service/logout/api\nGET /identity/sessions/whoami?tokenize_as=desktop"
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(requests, "\n") != expected {
		t.Fatal("native requests did not use fixed routes or methods")
	}
}

func TestNativeUntrustedActionAndRedirect(t *testing.T) {
	var outbound atomic.Int32
	other := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { outbound.Add(1) }))
	defer other.Close()
	tests := map[string]func(*nativeDeployment) string{
		"other service": func(*nativeDeployment) string { return other.URL + "/self-service/login?flow=" + fixtureNativeFlow },
		"management": func(d *nativeDeployment) string {
			return d.ManagementURL + "/self-service/login?flow=" + fixtureNativeFlow
		},
		"management API": func(d *nativeDeployment) string {
			return d.ManagementURL + "/api/self-service/login?flow=" + fixtureNativeFlow
		},
		"prefix traversal": func(d *nativeDeployment) string {
			return d.IdentityURL + "/../self-service/login?flow=" + fixtureNativeFlow
		},
		"other flow": func(d *nativeDeployment) string {
			return d.IdentityURL + "/self-service/login?flow=" + fixtureNativeSubject
		},
		"other path": func(d *nativeDeployment) string { return d.IdentityURL + "/sessions/fake?flow=" + fixtureNativeFlow },
		"redirect parameter": func(d *nativeDeployment) string {
			return d.IdentityURL + "/self-service/login?next=external&flow=" + fixtureNativeFlow
		},
	}
	for label, target := range tests {
		t.Run(label, func(t *testing.T) {
			var d *nativeDeployment
			d = fixtureNativeDeployment(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" || r.URL.Path != "/identity/self-service/login/api" {
					t.Error("password reached unapproved action")
				}
				json.NewEncoder(w).Encode(fixtureNativeLoginForm(target(d)))
			}))
			if _, err := d.Login(t.Context(), "fixture", "fixture-secret"); !errors.Is(err, errNativeProtocol) {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
	for _, stage := range []string{"form", "password", "session", "logout"} {
		t.Run(stage+" redirect", func(t *testing.T) {
			var d *nativeDeployment
			d = fixtureNativeDeployment(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if stage == "password" && r.Method == "GET" {
					json.NewEncoder(w).Encode(fixtureNativeLoginForm(d.IdentityURL + "/self-service/login?flow=" + fixtureNativeFlow))
					return
				}
				http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
			}))
			var err error
			switch stage {
			case "session":
				_, err = d.Refresh(t.Context(), fixtureNativeSession)
			case "logout":
				err = d.Logout(t.Context(), fixtureNativeSession)
			default:
				_, err = d.Login(t.Context(), "fixture", "fixture-secret")
			}
			if !errors.Is(err, errNativeProtocol) {
				t.Fatalf("redirect did not fail closed: %v", err)
			}
		})
	}
	if outbound.Load() != 0 {
		t.Fatal("connected to unapproved origin")
	}
}

func TestNativeSameOriginSessionRedirectRejected(t *testing.T) {
	var requests atomic.Int32
	d := fixtureNativeDeployment(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path != "/identity/sessions/whoami" {
			t.Error("session request left the identity prefix")
		}
		http.Redirect(w, r, "/api/users/current", http.StatusTemporaryRedirect)
	}))
	if _, err := d.Refresh(t.Context(), fixtureNativeSession); !errors.Is(err, errNativeProtocol) || requests.Load() != 1 {
		t.Fatal("followed same-origin redirect or accepted an unverified session")
	}
}

func TestSupabaseRefreshRejectionRequiresIssuerEvidence(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		want   error
	}{
		{401, "gateway", errNativeUnavailable},
		{403, "<html>network policy</html>", errNativeUnavailable},
		{400, `{"error_code":"unexpected_failure"}`, errNativeUnavailable},
		{409, `{"error":"invalid_grant"}`, errNativeUnavailable},
		{429, `{"error_code":"session_expired"}`, errNativeUnavailable},
		{400, `{"error":"invalid_grant"}`, errNativeExpired},
		{401, `{"error_code":"refresh_token_not_found"}`, errNativeExpired},
		{400, `{"error_code":"refresh_token_already_used"}`, errNativeExpired},
		{403, `{"error_code":"session_not_found"}`, errNativeExpired},
		{422, `{"error_code":"session_expired"}`, errNativeExpired},
		{403, `{"error_code":"user_banned"}`, errNativeExpired},
	} {
		d := fixtureNativeDeployment(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, tc.body)
		}))
		d.publishableKey = "sb_publishable_test"
		g, err := d.Refresh(t.Context(), fixtureNativeSession)
		if g != (nativeGrant{}) || !errors.Is(err, tc.want) {
			t.Errorf("refresh status %d: %v; want %v", tc.status, err, tc.want)
		}
	}
}

func TestNativeExpiredSessionAndErrorPrivacy(t *testing.T) {
	for _, test := range []struct {
		name     string
		status   int
		expected error
	}{
		{"revoked", 401, errNativeExpired}, {"needs identity verification", 403, errNativeExpired}, {"server unavailable", 503, errNativeUnavailable}, {"request timeout", 408, errNativeUnavailable}, {"rate limited", 429, errNativeUnavailable}, {"bad protocol", 400, errNativeProtocol},
	} {
		t.Run(test.name, func(t *testing.T) {
			d := fixtureNativeDeployment(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, "DO_NOT_DISPLAY raw server body with sensitive data", test.status)
			}))
			if _, err := d.Refresh(t.Context(), fixtureNativeSession); !errors.Is(err, test.expected) {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
	for _, test := range []string{"inactive", "expired session", "mismatched subject", "wrong issuer", "expired JWT"} {
		t.Run(test, func(t *testing.T) {
			var d *nativeDeployment
			d = fixtureNativeDeployment(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				until := time.Now().Add(time.Minute)
				sessionExpiry := until.Add(time.Hour)
				sub, iss := fixtureNativeSubject, d.IdentityURL
				switch test {
				case "expired session":
					sessionExpiry = time.Now().Add(-time.Minute)
				case "mismatched subject":
					sub = fixtureNativeFlow
				case "wrong issuer":
					iss = "https://unexpected.invalid"
				case "expired JWT":
					until = time.Now().Add(-time.Minute)
				}
				json.NewEncoder(w).Encode(map[string]any{"active": test != "inactive", "expires_at": sessionExpiry, "identity": map[string]string{"id": fixtureNativeSubject}, "tokenized": fixtureNativeJWT(iss, sub, until)})
			}))
			want := errNativeProtocol
			if test == "inactive" || test == "expired session" {
				want = errNativeExpired
			}
			if _, err := d.Refresh(t.Context(), fixtureNativeSession); !errors.Is(err, want) {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestNativeTrustAndCredentialFailures(t *testing.T) {
	d, err := newNativeDeployment("https://MGMT.Example:443/", "https://IDENT.Example:443/auth/")
	if err != nil || d.ManagementURL != "https://mgmt.example" || d.IdentityURL != "https://ident.example/auth" {
		t.Fatal("invalid normalized origins")
	}
	same, _ := newNativeDeployment(d.ManagementURL, d.IdentityURL)
	other, _ := newNativeDeployment("https://other.example", d.IdentityURL)
	if d.key() != same.key() || d.key() == other.key() {
		t.Fatal("deployment binding is not stable or distinct")
	}
	for _, cfg := range [][2]string{
		{d.ManagementURL, "http://other.invalid"}, {d.ManagementURL, "https://user@other.invalid"}, {d.ManagementURL, "https://other.invalid/#fragment"}, {d.ManagementURL, "https://other.invalid?query"}, {d.ManagementURL, "https://other.invalid/%2e%2e/admin"}, {d.ManagementURL, "https://other.invalid/a/../admin"}, {d.ManagementURL, "https://other.invalid:0"}, {d.ManagementURL + "/api", d.IdentityURL},
		{d.ManagementURL, d.ManagementURL}, {d.ManagementURL, d.ManagementURL + "/api"},
		{d.ManagementURL, d.ManagementURL + "/management/identity"}, {d.ManagementURL, d.ManagementURL + "/identity/extra"},
	} {
		if _, err := newNativeDeployment(cfg[0], cfg[1]); !errors.Is(err, errNativeConfig) {
			t.Fatal("unsafe deployment accepted")
		}
	}
	var bad *nativeDeployment
	bad = fixtureNativeDeployment(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			json.NewEncoder(w).Encode(fixtureNativeLoginForm(bad.IdentityURL + "/self-service/login?flow=" + fixtureNativeFlow))
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, "fixture-secret is wrong")
	}))
	if _, err := bad.Login(t.Context(), "fixture", "fixture-secret"); err != errInvalidCredentials || strings.Contains(err.Error(), "fixture-secret") {
		t.Fatal("credential errors expose details")
	}
	bad.http.Transport = nil // actual untrusted TLS leaf; no permissive retry or HTTP fallback.
	if _, err := bad.Login(t.Context(), "fixture", "fixture-secret"); !errors.Is(err, errNativeSecureConnection) {
		t.Fatalf("untrusted TLS error misclassified: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := bad.Refresh(ctx, fixtureNativeSession); !errors.Is(err, context.Canceled) {
		t.Fatal("canceled request was not canceled")
	}
}
