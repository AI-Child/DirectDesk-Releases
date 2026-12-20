package main

import (
	"bytes"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const recoveryAccess = "synthetic-rotated-access"

// All HTTP responses come from memory. No sockets are opened.
func recoveryCloud(t *testing.T, status int, body string) {
	t.Helper()
	previous := cloudHTTP
	cloudHTTP = &http.Client{Transport: tokenTransport(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodGet || req.URL.Path != "/api/users/current" ||
			req.Header.Get("Authorization") != "Bearer "+recoveryAccess {
			t.Fatal("unexpected request or bearer in isolated account test")
		}
		if status == 0 {
			return nil, &net.DNSError{Err: "simulated resolver timeout", Name: "fixture.invalid", IsTimeout: true, IsTemporary: true}
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	t.Cleanup(func() { cloudHTTP = previous })
}

func recoverySessions(t *testing.T) (sessionToken, sessionToken, string) {
	t.Helper()
	t.Setenv("LOCALAPPDATA", t.TempDir())
	path, err := tokenPath()
	if err != nil || path != filepath.Join(os.Getenv("LOCALAPPDATA"), "DirectDesk", "accounts", "session.dpapi") {
		t.Fatal("session path escaped isolated test storage")
	}
	previous := sessionToken{
		Owner: "fixture-owner", Access: "synthetic-previous-access", ID: "synthetic-previous-id",
		Refresh: "synthetic-previous-refresh", UseID: true, Expires: time.Unix(1600000000, 0).UTC(),
	}
	next := sessionToken{
		Owner: previous.Owner, Access: recoveryAccess, ID: "synthetic-rotated-id",
		Refresh: "synthetic-rotated-refresh", UseID: true, Expires: time.Unix(1900000000, 0).UTC(),
	}
	if err := saveSession(previous); err != nil {
		t.Fatalf("seed isolated DPAPI state: %v", err)
	}
	return previous, next, path
}

func TestManagementAccountErrorClassification(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		code   string
	}{
		{"unauthorized", 401, "temporarily_unavailable"},
		{"forbidden", 403, "temporarily_unavailable"},
		{"rate-limited", 429, "temporarily_unavailable"},
		{"server-error", 500, "temporarily_unavailable"},
		{"unavailable", 503, "temporarily_unavailable"},
		{"network-unreachable", 0, "temporarily_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recoveryCloud(t, tc.status, "{}")
			var out any
			readErr := readAPI(t.Context(), recoveryAccess, "/api/users/current", &out)
			owner, ownerErr := currentOwner(t.Context(), recoveryAccess)
			if owner != "" {
				t.Fatal("owner returned on an unsuccessful directory response")
			}
			for _, err := range []error{readErr, ownerErr} {
				if err == nil || accountError(err).Code != tc.code {
					t.Fatalf("unexpected account error classification for %s", tc.name)
				}
			}
		})
	}
	if accountError(errors.New("unclassified failure")).Code != "" {
		t.Fatal("unexpected recovery action for unclassified error")
	}
}

func TestRotatedSessionPersistsDuringOutageAndRequiresOwnerOnRetry(t *testing.T) {
	previous, next, path := recoverySessions(t)
	recoveryCloud(t, http.StatusServiceUnavailable, "{}")
	if err := verifyRenewedSession(t.Context(), previous, next, true); !errors.Is(err, errTemporarilyUnavailable) {
		t.Fatal("unconfirmed rotated credentials permitted a session or lost the retry classification")
	}
	onDisk, err := os.ReadFile(path)
	if err != nil || len(onDisk) == 0 || bytes.Contains(onDisk, []byte(next.Access)) || bytes.Contains(onDisk, []byte(next.Refresh)) {
		t.Fatal("rotated credentials missing or unprotected on disk")
	}
	restored, err := readSession()
	if err != nil || restored != next {
		t.Fatal("provider's rotated credentials and expected owner were not retained together")
	}
	if err := verifyRenewedSession(t.Context(), restored, restored, true); !errors.Is(err, errTemporarilyUnavailable) {
		t.Fatal("locally restored credentials bypassed the unavailable owner check")
	}
	recoveryCloud(t, http.StatusOK, `{"id":"fixture-owner"}`)
	if err := verifyRenewedSession(t.Context(), restored, restored, true); err != nil {
		t.Fatalf("owner confirmed after recovery, but session remained unavailable: %v", err)
	}
}

func TestUnconfirmedRotationSurvivesRestartWithoutAuthorizingAccess(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"unauthorized", 401, "{}"}, {"forbidden", 403, "{}"},
		{"empty owner", 200, "{}"}, {"blank owner", 200, `{"id":"   "}`},
		{"wrong type", 200, `{"id":23}`}, {"incomplete response", 200, `{"id":`},
		{"gateway page", 200, "<html>offline</html>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old, next, _ := recoverySessions(t)
			recoveryCloud(t, tc.status, tc.body)
			err := verifyRenewedSession(t.Context(), old, next, true)
			if err == nil || accountError(err).Code != "temporarily_unavailable" ||
				errors.Is(err, errDirectoryReadUnavailable) || errors.Is(err, errReauthRequired) {
				t.Errorf("directory rejection permitted grace or forced login: %v", err)
			}
			saved, err := readSession()
			if err != nil || saved != next {
				t.Fatal("Windows retained a superseded grant after issuer rotation")
			}
			if err := verifyRenewedSession(t.Context(), saved, saved, true); err == nil {
				t.Fatal("saved credentials bypassed a rejected owner check")
			}
			recoveryCloud(t, http.StatusOK, `{"id":"other-owner"}`)
			if err := verifyRenewedSession(t.Context(), saved, saved, true); err == nil {
				t.Fatal("reopened session accepted a different owner")
			}
			recoveryCloud(t, http.StatusOK, `{"id":"fixture-owner"}`)
			if err := verifyRenewedSession(t.Context(), saved, saved, true); err != nil {
				t.Fatal("reopened session did not recover after directory confirmation")
			}
		})
	}
}

func TestConfirmedRotationStoresVerifiedSession(t *testing.T) {
	previous, next, _ := recoverySessions(t)
	recoveryCloud(t, http.StatusOK, `{"id":"fixture-owner"}`)
	if err := verifyRenewedSession(t.Context(), previous, next, true); err != nil {
		t.Fatalf("verified renewal was refused: %v", err)
	}
	restored, err := readSession()
	if err != nil || restored != next {
		t.Fatal("verified rotation did not persist its updated credentials")
	}
}

func TestRenewalDenialPreservesExistingProtectedSession(t *testing.T) {
	for _, tc := range []struct {
		name, nextOwner, body, code string
		status                      int
	}{
		{"changed-local-owner", "other-owner", `{"id":"other-owner"}`, "", 200},
		{"changed-local-owner-during-outage", "other-owner", "{}", "", 503},
		{"different-cloud-owner", "fixture-owner", `{"id":"other-owner"}`, "", 200},
		{"blocked", "fixture-owner", `{"id":"fixture-owner","is_blocked":true}`, "", 200},
		{"approval-pending", "fixture-owner", `{"id":"fixture-owner","pending_approval":true}`, "", 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			previous, next, path := recoverySessions(t)
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal("missing baseline protected session")
			}
			recoveryCloud(t, tc.status, tc.body)
			next.Owner = tc.nextOwner
			err = verifyRenewedSession(t.Context(), previous, next, true)
			if err == nil || accountError(err).Code != tc.code {
				t.Fatalf("unexpected decision for %s", tc.name)
			}
			after, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatal("rejected identity changed persisted protected state")
			}
		})
	}
}

func TestTemporarySessionStaysInMemoryAfterRefresh(t *testing.T) {
	previous, next, path := recoverySessions(t)
	if err := forgetSession(); err != nil {
		t.Fatal(err)
	}
	recoveryCloud(t, http.StatusOK, `{"id":"fixture-owner"}`)
	if err := verifyRenewedSession(t.Context(), previous, next, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("session-only rotation persisted account credentials")
	}
	if err := forgetSession(); err != nil {
		t.Fatal("sign-out must be idempotent")
	}
}
