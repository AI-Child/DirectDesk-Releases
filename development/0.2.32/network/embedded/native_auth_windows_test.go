package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

func TestNativeWindowsDeploymentSelection(t *testing.T) {
	product := nativeEndpoints{management: "https://service.example", identity: "https://service.example/identity"}
	enterprise := nativeEndpoints{management: "https://managed.example", identity: "https://id.managed.example"}
	rotating := nativeEndpoints{management: product.management, identity: "https://service.example/auth/v1", publishableKey: "sb_publishable_example"}
	empty := nativeEndpoints{}
	for _, tc := range []struct {
		name       string
		builtIn    nativeEndpoints
		machine    *nativeEndpoints
		machineErr error
		want       *nativeEndpoints
		bad        bool
	}{
		{"cloud distribution", empty, nil, nil, nil, false},
		{"product distribution", product, nil, nil, &product, false},
		{"rotating device sessions", rotating, nil, nil, &rotating, false},
		{"machine selects rotating provider", product, &rotating, nil, &rotating, false},
		{"secret server key", nativeEndpoints{management: rotating.management, identity: rotating.identity, publishableKey: "sb_secret_example"}, nil, nil, nil, true},
		{"incorrect provider path", nativeEndpoints{management: rotating.management, identity: product.identity, publishableKey: rotating.publishableKey}, nil, nil, nil, true},
		{"missing built-in identity", nativeEndpoints{management: product.management}, nil, nil, nil, true},
		{"missing built-in management", nativeEndpoints{identity: product.identity}, nil, nil, nil, true},
		{"insecure built-in URL", nativeEndpoints{management: product.management, identity: "http://identity.example"}, nil, nil, nil, true},
		{"overlapping built-in routes", nativeEndpoints{management: product.management, identity: product.management + "/api"}, nil, nil, nil, true},
		{"machine overrides both product endpoints", product, &enterprise, nil, &enterprise, false},
		{"machine overrides cloud default", empty, &enterprise, nil, &enterprise, false},
		{"machine replaces even incomplete build pair", nativeEndpoints{identity: product.identity}, &enterprise, nil, &enterprise, false},
		{"present but empty machine policy", product, &empty, nil, nil, true},
		{"missing machine identity", product, &nativeEndpoints{management: enterprise.management}, nil, nil, true},
		{"missing machine management", product, &nativeEndpoints{identity: enterprise.identity}, nil, nil, true},
		{"bad machine route", product, &nativeEndpoints{management: product.management, identity: product.management}, nil, nil, true},
		{"unreadable machine policy", product, nil, errors.New("access denied"), nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := selectNativeDeployment(tc.machine, tc.machineErr, tc.builtIn.bundledDeployment)
			if tc.bad {
				if got != nil || !errors.Is(err, errNativeConfig) {
					t.Fatal("invalid configuration did not fail closed")
				}
				return
			}
			if err != nil || (got == nil) != (tc.want == nil) {
				t.Fatal("selected the wrong account mode")
			}
			if got != nil && (got.ManagementURL != tc.want.management || got.IdentityURL != tc.want.identity || got.publishableKey != tc.want.publishableKey) {
				t.Fatal("selected the wrong endpoints")
			}
		})
	}
}

func TestNativeWindowsDeploymentBindingAndRevocation(t *testing.T) {
	var d *nativeDeployment
	var calls atomic.Int32
	var whoamiStatus atomic.Int32
	var currentSubject atomic.Value
	currentSubject.Store(fixtureNativeSubject)
	d = fixtureNativeDeployment(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		subject := currentSubject.Load().(string)
		switch r.URL.Path {
		case "/identity/self-service/login/api":
			json.NewEncoder(w).Encode(fixtureNativeLoginForm(d.IdentityURL + "/self-service/login?flow=" + fixtureNativeFlow))
		case "/identity/self-service/login":
			json.NewEncoder(w).Encode(map[string]any{"session_token": fixtureNativeSession, "session": map[string]any{"active": true, "identity": map[string]string{"id": subject}}})
		case "/identity/sessions/whoami":
			if status := whoamiStatus.Load(); status != 0 {
				w.WriteHeader(int(status))
				return
			}
			// The server session expires before this JWT. Resume must respect the
			// session boundary even when the management credential lives longer.
			json.NewEncoder(w).Encode(map[string]any{"active": true, "expires_at": time.Now().Add(25 * time.Second), "identity": map[string]string{"id": subject}, "tokenized": fixtureNativeJWT(d.IdentityURL, subject, time.Now().Add(time.Hour))})
		case "/identity/self-service/logout/api":
			whoamiStatus.Store(http.StatusUnauthorized)
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Error("unexpected native request")
			http.NotFound(w, r)
		}
	}))
	ctx := t.Context()
	previous, err := d.login(ctx, "fixture", "fixture-secret")
	if err != nil || !d.matches(previous) || previous.Owner != "" || previous.Refresh != "" || previous.ID != "" || previous.UseID ||
		previous.NativeDeployment != d.key() || previous.NativeSubject != fixtureNativeSubject || previous.NativeSession != fixtureNativeSession ||
		time.Until(previous.Expires) > 26*time.Second {
		t.Fatalf("invalid native session binding: %v", err)
	}
	previous.Owner = fixtureNativeSubject
	for _, corrupt := range []func(*sessionToken){
		func(s *sessionToken) { s.NativeDeployment = "wrong" },
		func(s *sessionToken) { s.NativeSession = "" },
		func(s *sessionToken) { s.NativeSubject = "" },
		func(s *sessionToken) { s.Owner = fixtureNativeFlow },
		func(s *sessionToken) { s.ID = "cloud-id" },
		func(s *sessionToken) { s.Refresh = "cloud-refresh" },
		func(s *sessionToken) { s.UseID = true },
	} {
		bad := previous
		corrupt(&bad)
		n := calls.Load()
		if d.matches(bad) {
			t.Fatal("accepted foreign or mixed session")
		}
		if _, err := d.renew(ctx, bad); !errors.Is(err, errReauthRequired) {
			t.Fatal("invalid session reached renewal")
		}
		if err := d.revoke(ctx, bad); !errors.Is(err, errReauthRequired) {
			t.Fatal("invalid session reached revocation")
		}
		if n != calls.Load() {
			t.Fatal("foreign credential left this process")
		}
	}
	before := calls.Load()
	renewed, err := d.renew(ctx, previous)
	if err != nil || calls.Load() != before+1 || renewed.Owner != previous.Owner || renewed.NativeSession != previous.NativeSession || !d.matches(renewed) {
		t.Fatal("native renewal failed to revalidate original owner")
	}
	currentSubject.Store(fixtureNativeFlow)
	if got, err := d.renew(ctx, previous); !errors.Is(err, errReauthRequired) || got != previous {
		t.Fatal("session unexpectedly changed owner")
	}
	currentSubject.Store(fixtureNativeSubject)
	whoamiStatus.Store(http.StatusServiceUnavailable)
	if got, err := d.renew(ctx, previous); !errors.Is(err, errTemporarilyUnavailable) || got != previous {
		t.Fatal("temporary outage changed stored session")
	}
	whoamiStatus.Store(0)
	if err := d.revoke(ctx, previous); err != nil {
		t.Fatal("valid session failed to revoke")
	}
	if _, err := d.renew(ctx, previous); !errors.Is(err, errReauthRequired) {
		t.Fatal("revoked session did not require sign-in")
	}
}

func TestNativeWindowsErrorMapping(t *testing.T) {
	for _, tc := range []struct{ in, out error }{
		{errInvalidCredentials, errInvalidCredentials}, {errNativeExpired, errReauthRequired},
		{errNativeUnavailable, errTemporarilyUnavailable}, {context.DeadlineExceeded, errTemporarilyUnavailable},
		{context.Canceled, errLoginCanceled}, {errNativeSecureConnection, errNativeSecureConnection},
		{errNativeConfig, errNativeConfig}, {errNativeProtocol, errNativeProtocol}, {nil, nil},
	} {
		if !errors.Is(nativeAccountError(tc.in), tc.out) {
			t.Fatal("incorrect Windows UI error")
		}
	}
}
