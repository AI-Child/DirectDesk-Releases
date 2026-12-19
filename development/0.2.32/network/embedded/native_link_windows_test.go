package main

import (
	"bytes"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestNativeProtectedProfilesAndSignOut(t *testing.T) {
	cloudSession, _, cloudPath := recoverySessions(t)
	owner := "6ad93409-be03-4a70-9686-65c63b932f4c"
	deployment := func(host string) *nativeDeployment {
		d, err := newNativeDeployment("https://"+host, "https://identity.example.invalid")
		if err != nil {
			t.Fatal("invalid synthetic HTTPS deployment")
		}
		return d
	}
	a, b := deployment("one.example.invalid"), deployment("two.example.invalid")
	local := func(d *nativeDeployment) sessionToken {
		return sessionToken{Access: "synthetic-management-access", Owner: owner, NativeDeployment: d.key(),
			NativeSubject: owner, NativeSession: "synthetic-kratos-session", Expires: time.Now().UTC().Round(0)}
	}
	first, second := local(a), local(b)
	for _, token := range []sessionToken{first, second} {
		if err := saveSession(token); err != nil {
			t.Fatal("save isolated native DPAPI record")
		}
		p, err := deploymentTokenPath(token.NativeDeployment)
		if err != nil || p == cloudPath || filepath.Dir(filepath.Dir(p)) != filepath.Dir(cloudPath) {
			t.Fatal("native cache escaped namespace")
		}
		blob, err := os.ReadFile(p)
		if err != nil || len(blob) == 0 || bytes.Contains(blob, []byte(token.Access)) || bytes.Contains(blob, []byte(token.NativeSession)) {
			t.Fatal("native session missing or cleartext")
		}
		restored, err := readSessionFor(token.NativeDeployment)
		if err != nil || restored != token {
			t.Fatal("native DPAPI restore failed")
		}
	}
	la, lb := link{native: a}, link{native: b}
	if la.accountScope(owner) == lb.accountScope(owner) || la.accountScope(owner) == accountTag(owner) ||
		la.accountScope(owner) == la.accountScope("another-owner") {
		t.Fatal("device enrollment and pairing profile collides")
	}
	pathA, _ := deploymentTokenPath(a.key())
	pathB, _ := deploymentTokenPath(b.key())
	encryptedB, _ := os.ReadFile(pathB)
	if err := os.WriteFile(pathA, encryptedB, 0600); err != nil {
		t.Fatal("test setup")
	}
	if _, err := readSessionFor(a.key()); err == nil {
		t.Fatal("accepted an encrypted session from a different deployment")
	}
	if err := forgetSessionFor(a.key()); err != nil {
		t.Fatal("sign-out did not clear its deployment")
	}
	if _, err := readSessionFor(a.key()); !os.IsNotExist(err) {
		t.Fatal("signed-out deployment remains")
	}
	if other, err := readSessionFor(b.key()); err != nil || other != second {
		t.Fatal("sign-out changed another native deployment")
	}
	if old, err := readSession(); err != nil || old != cloudSession {
		t.Fatal("native actions changed the cloud login")
	}
	if _, err := deploymentTokenPath("../another-profile"); err == nil {
		t.Fatal("invalid deployment ID accepted")
	}
}

func TestNativeModeDiscoveredByResumeAndBoundToLocalPolicy(t *testing.T) {
	t.Setenv("LOCALAPPDATA", t.TempDir())
	d, err := newNativeDeployment("https://management.example.invalid", "https://identity.example.invalid")
	if err != nil {
		t.Fatal("fixture configuration")
	}
	var messages []response
	l := link{ctx: t.Context(), native: d, emit: func(r response) { messages = append(messages, r) }}
	if err := l.handle(command{Op: "resume"}); err != nil || len(messages) != 1 || messages[0].Kind != "signedOut" || messages[0].AuthMode != "native" {
		t.Fatal("configured Windows client cannot discover native login")
	}
	if err := l.handle(command{Op: "login"}); err != nil || len(messages) != 2 || messages[1].Kind != "signedOut" {
		t.Fatal("configured client attempted browser login")
	}
	l.native = nil
	if err := l.handle(command{Op: "nativeLogin", Username: "synthetic", Password: "not-a-real-password"}); err == nil || len(messages) != 2 {
		t.Fatal("unconfigured client accepted native credentials")
	}
	l.configError = errNativeConfig
	if err := l.handle(command{Op: "resume"}); !errors.Is(err, errNativeConfig) || len(messages) != 2 {
		t.Fatal("broken machine deployment silently enabled another login mode")
	}
	for _, tc := range []struct {
		raw string
		ok  bool
	}{
		{"https://management.example.invalid:443/", true}, {"https://other.example.invalid", false},
		{"https://management.example.invalid:1234", false}, {"http://management.example.invalid", false},
		{"https://user@management.example.invalid", false}, {"https://management.example.invalid/api", false},
		{"https://management.example.invalid/?token=foo", false}, {"https://management.example.invalid/#anchor", false},
	} {
		u, _ := url.Parse(tc.raw)
		if matchingManagement(u, d.ManagementURL) != tc.ok {
			t.Fatal("stored engine origin pin mismatch")
		}
	}
	if accountError(errInvalidCredentials).Code != "invalid_credentials" {
		t.Fatal("wrong password cannot be shown safely")
	}
}
