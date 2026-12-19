package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

func TestScanLoginDecisions(t *testing.T) {
	for _, decision := range []string{"approve", "approveLimited", "approveOnce", "deny", "expire", "cancel", "timeout", "invalidLink"} {
		t.Run(decision, func(t *testing.T) {
			t.Parallel()
			const publicCode = "TEST-ONLY"
			const privateCode = "private-device-grant"
			remember := decision != "approveOnce"
			scopes := []string{"openid", "email"}
			if !remember || decision == "approveLimited" {
				scopes = append(scopes, "offline_access")
			}
			wantScope := "openid email"
			if remember {
				wantScope += " offline_access"
			}
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/device" {
					if r.FormValue("scope") != wantScope || r.FormValue("audience") != "test-audience" {
						t.Error("unexpected authorization request scope or audience")
					}
					complete := activationPage + "?user_code=" + publicCode
					if decision == "invalidLink" {
						complete += "&extra=1"
					}
					ttl, interval := 60, 1
					if decision == "timeout" {
						ttl, interval = 1, 5
					}
					json.NewEncoder(w).Encode(map[string]any{"verification_uri": activationPage, "verification_uri_complete": complete, "user_code": publicCode, "device_code": privateCode, "expires_in": ttl, "interval": interval})
					return
				}
				if r.URL.Path != "/token" || r.FormValue("device_code") != privateCode || r.FormValue("client_id") != "pc" {
					t.Error("unexpected token request")
				}
				if strings.HasPrefix(decision, "approve") {
					body := map[string]any{"access_token": "synthetic-access", "token_type": "Bearer", "expires_in": 120}
					if decision == "approve" {
						body["refresh_token"] = "synthetic-refresh"
					}
					json.NewEncoder(w).Encode(body)
					return
				}
				if decision != "deny" && decision != "expire" {
					t.Error("unexpected poll after termination")
				}
				w.WriteHeader(http.StatusBadRequest)
				code := "expired_token"
				if decision == "deny" {
					code = "access_denied"
				}
				json.NewEncoder(w).Encode(map[string]string{"error": code})
			}))
			defer server.Close()
			cfg := deviceProvider{audience: "test-audience", config: oauth2.Config{
				ClientID: "pc", Scopes: scopes,
				Endpoint: oauth2.Endpoint{DeviceAuthURL: server.URL + "/device", TokenURL: server.URL + "/token", AuthStyle: oauth2.AuthStyleInParams},
			}}
			var kinds []string
			result, err := scanWithProvider(ctx, cfg, remember, func(r response) {
				kinds = append(kinds, r.Kind)
				if r.Kind == "scanCode" {
					raw, _ := json.Marshal(r)
					if r.Code != publicCode || len(r.Modules) < 21*21 || strings.Contains(string(raw), privateCode) {
						t.Error("invalid viewer challenge")
					}
					if decision == "cancel" {
						cancel()
					}
				}
			})
			wantErr := map[string]error{"deny": errScanDenied, "expire": errScanExpired, "cancel": errLoginCanceled, "timeout": errScanExpired, "invalidLink": errOAuthProtocol}[decision]
			if !errors.Is(err, wantErr) {
				t.Fatalf("unexpected result: %v", err)
			}
			if strings.HasPrefix(decision, "approve") {
				wantRefresh := ""
				if decision == "approve" {
					wantRefresh = "synthetic-refresh"
				}
				if result.DeviceGrantClient != "pc" || result.Access != "synthetic-access" || result.Refresh != wantRefresh ||
					strings.Join(kinds, ",") != "scanCode,scanApproved" {
					t.Error("unexpected approved session")
				}
			} else if result.Access != "" || strings.Contains(strings.Join(kinds, ","), "scanApproved") || (decision == "invalidLink" && len(kinds) != 0) {
				t.Error("unexpected session or challenge")
			}
		})
	}
}
