package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/oauth2"
	"google.golang.org/grpc/test/bufconn"
)

func TestDirectoryUsesAccountOwnerAndNetworkIdentity(t *testing.T) {
	local := netip.MustParseAddr("100.64.0.1")
	makePeer := func(id, owner, name, ip string) directoryPeer {
		return directoryPeer{ID: id, Owner: owner, Hostname: "directdesk-" + name, DNSLabel: "directdesk-" + name, IP: ip, Connected: true}
	}
	self := makePeer("one", "owner-a", "home", local.String())
	bz := makePeer("two", "owner-a", "bz", "100.64.0.2")
	other := makePeer("three", "owner-b", "other", "100.64.0.3")
	keyOnly := makePeer("four", "", "ownerless", "100.64.0.4")
	apiPeers := []directoryPeer{self, bz, other, keyOnly}
	lookup := func(ip netip.Addr) (string, string) {
		if ip.String() == bz.IP {
			return "bz-public-key", "directdesk-bz.example."
		}
		return "unexpected-key", "unrelated.example"
	}
	list, allowed := ownedDevices("owner-a", local, apiPeers, lookup)
	if checkLocalRegistration("owner-a", local, apiPeers) != nil || len(list) != 1 || list[0].ID != "two" || !list[0].Online || len(allowed) != 1 || allowed["two"].key != "bz-public-key" {
		t.Fatal("same-account binding failed")
	}
	if checkLocalRegistration("owner-b", local, apiPeers) != errLocalRegistration ||
		checkLocalRegistration("owner-a", local, append(apiPeers, self)) != errLocalRegistration {
		t.Fatal("ambiguous local identity accepted")
	}
	other.IP = bz.IP
	_, allowed = ownedDevices("owner-a", local, []directoryPeer{self, bz, other}, lookup)
	if len(allowed) != 0 {
		t.Fatal("ambiguous peer address accepted")
	}
	bz.DNSLabel = "DirectDesk-BZ.example"
	list, allowed = ownedDevices("owner-a", local, []directoryPeer{self, bz}, lookup)
	if len(allowed) != 1 || !list[0].Online {
		t.Fatal("management FQDN rejected")
	}
	bz.DNSLabel = "directdesk-bz.different.example"
	_, allowed = ownedDevices("owner-a", local, []directoryPeer{self, bz}, lookup)
	if len(allowed) != 0 {
		t.Fatal("same label from a different domain accepted")
	}
	bz.DNSLabel = "unrelated"
	list, allowed = ownedDevices("owner-a", local, []directoryPeer{self, bz}, lookup)
	if len(list) != 1 || list[0].Online || len(allowed) != 0 {
		t.Fatal("mismatched peer accepted")
	}
	bz.ApprovalRequired = true
	list, allowed = ownedDevices("owner-a", local, []directoryPeer{self, bz}, lookup)
	if len(list) != 0 || len(allowed) != 0 {
		t.Fatal("unapproved peer advertised")
	}
}

func TestFirstDirectoryRetriesOnlyPendingLocalRegistration(t *testing.T) {
	local := netip.MustParseAddr("100.64.0.1")
	confirmed := directoryPeer{IP: local.String(), ID: "home", Owner: "owner-a"}
	rejected := confirmed
	rejected.ApprovalRequired = true
	expired := confirmed
	expired.LoginExpired = true
	missingID := confirmed
	missingID.ID = ""
	for _, peers := range [][]directoryPeer{{rejected}, {expired}, {missingID}} {
		if got := checkLocalRegistration(confirmed.Owner, local, peers); got != errLocalRegistration {
			t.Fatalf("invalid local entry classified as %v", got)
		}
	}

	synctest.Test(t, func(t *testing.T) {
		started := time.Now()
		reads := 0
		read := func() error {
			reads++
			switch reads {
			case 1:
				return checkLocalRegistration(confirmed.Owner, netip.Addr{}, nil)
			case 2:
				return checkLocalRegistration(confirmed.Owner, local, nil)
			default:
				return checkLocalRegistration(confirmed.Owner, local, []directoryPeer{confirmed})
			}
		}
		if err := waitForLocalRegistration(t.Context(), read); err != nil || reads != 3 || time.Since(started) != 2*time.Second {
			t.Fatalf("pending registration did not become confirmed: %v, reads %d", err, reads)
		}
	})

	synctest.Test(t, func(t *testing.T) {
		reads := 0
		pending := waitForLocalRegistration(t.Context(), func() error {
			reads++
			return checkLocalRegistration(confirmed.Owner, local, nil)
		})
		if reads != 4 || accountError(pending).Code != "temporarily_unavailable" {
			t.Fatalf("delayed registration did not request silent resume: %v, reads %d", pending, reads)
		}
		reads = 0
		conflict := waitForLocalRegistration(t.Context(), func() error {
			reads++
			return checkLocalRegistration("owner-b", local, []directoryPeer{confirmed})
		})
		if reads != 1 || conflict != errLocalRegistration || accountError(conflict).Code != "" {
			t.Fatalf("conflicting registration was retried: %v, reads %d", conflict, reads)
		}
	})
}

func TestExpiredPeerRemainsVisibleOnlyToOwnerWithoutAccess(t *testing.T) {
	self := netip.MustParseAddr("100.64.0.1")
	peer := directoryPeer{ID: "office", Hostname: "directdesk-office", DNSLabel: "office", Owner: "alice", IP: "100.64.0.2", Connected: true, LoginExpired: true}
	lookup := func(netip.Addr) (string, string) {
		t.Fatal("expired or excluded peer checked for a network binding")
		return "", ""
	}
	devices, bindings := ownedDevices("alice", self, []directoryPeer{peer}, lookup)
	if len(devices) != 1 || devices[0] != (device{ID: "office", Name: "office", Kind: "computer", LoginExpired: true}) || len(bindings) != 0 {
		t.Fatal("expected one informational card without a binding")
	}
	other, unapproved := peer, peer
	other.Owner = "bob"
	unapproved.ApprovalRequired = true
	for _, peers := range [][]directoryPeer{{peer, peer}, {other}, {unapproved}} {
		if list, access := ownedDevices("alice", self, peers, lookup); len(list) != 0 || len(access) != 0 {
			t.Fatal("ambiguous, unapproved or different owner's expired peer was visible")
		}
	}
	peer.LoginExpired = false
	devices, bindings = ownedDevices("alice", self, []directoryPeer{peer}, func(netip.Addr) (string, string) { return "key", "office" })
	if len(devices) != 1 || devices[0].LoginExpired || !devices[0].Online || bindings["office"].key != "key" {
		t.Fatal("revalidated owner and network did not restore a normal card")
	}
}

func TestDirectoryAliasesFailClosedAcrossRefresh(t *testing.T) {
	key := base64.StdEncoding.EncodeToString([]byte("0123456789abcdefghijklmnopqrstuv"))
	history := map[netip.Addr]string{}
	check := func(ids ...string) ([]device, map[string]binding) {
		ds := []device{}
		bs := map[string]binding{}
		for _, id := range ids {
			ds = append(ds, device{ID: id, Online: true})
			bs[id] = binding{key: key}
		}
		bindAliases(ds, bs, history)
		return ds, bs
	}
	first, bs := check("one")
	if len(bs) != 1 || first[0].PairingAddress == "" {
		t.Fatal("unique device rejected")
	}
	_, bs = check("one", "two")
	if len(bs) != 0 {
		t.Fatal("colliding devices accepted")
	}
	_, bs = check("two")
	if len(bs) != 0 {
		t.Fatal("previously colliding identity accepted after refresh")
	}
	if accountTag("owner-a") == accountTag("owner-b") || len(accountTag("owner-a")) != 64 {
		t.Fatal("account profile isolation")
	}
}

func TestNativeCallbackRequiresLocalHostAndState(t *testing.T) {
	codes := make(chan browserReply, 1)
	h := callbackHandler("localhost:53000", "test-state", codes)
	run := func(host, path string) int {
		req := httptest.NewRequest("GET", "http://"+host+path, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	if run("localhost:53000", "/?state=wrong&code=bad") != 400 ||
		run("unrelated.example", "/?state=test-state&code=bad") != 400 ||
		run("localhost:53000", "/?state=test-state&state=test-state&code=bad") != 400 ||
		run("localhost:53000", "/?state=test-state&code=bad&error=access_denied") != 400 ||
		len(codes) != 0 {
		t.Fatal("invalid callback accepted")
	}
	if run("localhost:53000", "/?state=test-state&code=synthetic") != 200 || <-codes != (browserReply{code: "synthetic"}) {
		t.Fatal("valid callback rejected")
	}
	if run("localhost:53000", "/?state=test-state&code=repeat") != 409 || len(codes) != 0 {
		t.Fatal("callback replay accepted")
	}
}

func TestBrowserReceiptRemovesCallbackQuery(t *testing.T) {
	const state = "private-callback-state"
	const code = "single-use-fixture-code"
	replies := make(chan browserReply, 1)
	handler := callbackHandler("localhost:53000", state, replies)
	result := httptest.NewRecorder()
	handler.ServeHTTP(result, httptest.NewRequest(http.MethodGet, "http://localhost:53000/?state="+state+"&code="+code, nil))
	if result.Code != http.StatusOK || (<-replies).code != code {
		t.Fatal("the client did not receive its one-time code")
	}
	body := result.Body.String()
	_, script, ok := strings.Cut(body, "<script>")
	script, _, closed := strings.Cut(script, "</script>")
	hash := sha256.Sum256([]byte(script))
	if !ok || !closed || script != "history.replaceState(null,'','/');" ||
		!strings.Contains(result.Header().Get("Content-Security-Policy"), "'sha256-"+base64.StdEncoding.EncodeToString(hash[:])+"'") {
		t.Fatal("the browser cannot clear the callback query under the page policy")
	}
	if result.Header().Get("Cache-Control") != "no-store" || result.Header().Get("Referrer-Policy") != "no-referrer" ||
		result.Header().Get("Content-Type") != "text/html; charset=utf-8" ||
		strings.Contains(body, state) || strings.Contains(body, code) {
		t.Fatal("the browser receipt exposes callback data")
	}
}

type tokenTransport func(*http.Request) (*http.Response, error)

func (f tokenTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestLateBrowserCallbackAndIndependentExchange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		if browserLoginWindow != 30*time.Minute {
			t.Fatal("browser login must wait thirty minutes")
		}
		start := time.Now()
		listener := bufconn.Listen(16 * 1024)
		transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return listener.DialContext(ctx) }}
		browser := &http.Client{Transport: transport}
		defer browser.CloseIdleConnections()
		receipt := make(chan error, 1)
		code, err := receiveBrowserCode(t.Context(), "localhost:53000", "test-state", []net.Listener{listener}, func() {
			go func() {
				time.Sleep(29*time.Minute + 59*time.Second)
				resp, err := browser.Get("http://localhost:53000/?state=test-state&code=synthetic")
				if err == nil {
					var body []byte
					body, err = io.ReadAll(resp.Body)
					resp.Body.Close()
					if err == nil && (resp.StatusCode != 200 || !strings.Contains(string(body), "已收到")) {
						err = errors.New("missing browser receipt")
					}
				}
				receipt <- err
			}()
		})
		if err != nil || code != "synthetic" {
			t.Fatalf("late callback rejected: %v", err)
		}
		if err := <-receipt; err != nil {
			t.Fatalf("browser did not receive complete response: %v", err)
		}
		issuer := &http.Client{Transport: tokenTransport(func(req *http.Request) (*http.Response, error) {
			deadline, found := req.Context().Deadline()
			if !found || time.Until(deadline) != tokenExchangeWindow {
				t.Fatal("exchange inherited the browser deadline or has no deadline")
			}
			time.Sleep(3 * time.Second)
			if err := req.Context().Err(); err != nil {
				return nil, err
			}
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}},
				Body: io.NopCloser(strings.NewReader(`{"access_token":"fixture","token_type":"Bearer"}`))}, nil
		})}
		ctx := context.WithValue(t.Context(), oauth2.HTTPClient, issuer)
		cfg := &oauth2.Config{ClientID: "fixture", Endpoint: oauth2.Endpoint{TokenURL: "https://issuer.invalid/token", AuthStyle: oauth2.AuthStyleInParams}}
		v, err := exchangeBrowserCode(ctx, cfg, code, "fixture-verifier")
		if err != nil || v.AccessToken != "fixture" || time.Since(start) <= browserLoginWindow {
			t.Fatalf("exchange did not survive the browser deadline: %v", err)
		}
	})
}

func TestBrowserTimeoutAndImmediateCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		_, err := receiveBrowserCode(t.Context(), "localhost:53000", "test-state", nil, func() {})
		if !errors.Is(err, errBrowserExpired) || time.Since(start) != 30*time.Minute {
			t.Fatalf("unexpected browser expiry: %v", err)
		}
	})
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	started := make(chan struct{})
	result := make(chan error, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		_, err := receiveBrowserCode(ctx, listener.Addr().String(), "test-state", []net.Listener{listener}, func() { close(started) })
		result <- err
	}()
	<-started
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, errLoginCanceled) {
			t.Fatalf("unexpected cancel result: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancellation did not release callback")
	}
	if conn, err := net.DialTimeout("tcp4", listener.Addr().String(), time.Second); err == nil {
		conn.Close()
		t.Fatal("listener still accepted connections after cancellation")
	}
}

func TestProviderCallbackErrorsAreSafeToDisplay(t *testing.T) {
	for _, tc := range []struct {
		query string
		want  error
	}{
		{"access_denied", errLoginDeclined}, {"opaque-provider-error", errBrowserIdentity},
	} {
		replies := make(chan browserReply, 1)
		handler := callbackHandler("localhost:53000", "test-state", replies)
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "http://localhost:53000/?state=test-state&error="+tc.query+"&error_description=private-fixture", nil))
		reply := <-replies
		if reply.code != "" || !errors.Is(reply.err, tc.want) {
			t.Fatalf("unexpected public error for %s", tc.query)
		}
	}
	for _, err := range []error{errLoginCanceled, errBrowserExpired, errLoginDeclined, errBrowserIdentity, errExchangeTimeout, errExchange} {
		for _, r := range err.Error() {
			if r < '\u3000' || r > '\uffef' {
				t.Fatal("public message rejected by desktop UI")
			}
		}
	}
}

func TestAuthenticationBoundaries(t *testing.T) {
	for _, u := range []string{"http://auth.netbird.io/login", "https://auth.netbird.io.example/login", "https://auth.netbird.io:444/login", "https://user@api.netbird.io/login"} {
		if officialLoginURL(u) {
			t.Fatal("unexpected login origin accepted")
		}
	}
	if !officialLoginURL("https://auth.netbird.io/login") {
		t.Fatal("official origin rejected")
	}
	// exp=1893456000, 2030-01-01 UTC. Never use the expiry as proof of identity.
	if !refreshAt("x.eyJleHAiOjE4OTM0NTYwMDB9.x", "", false).Equal(time.Unix(1893456000, 0)) {
		t.Fatal("incorrect refresh time")
	}
	msg := []byte("synthetic session secret")
	cipher, err := protect(msg, true)
	if err != nil || string(cipher) == string(msg) {
		t.Fatal("DPAPI protect failed")
	}
	plain, err := protect(cipher, false)
	if err != nil || string(plain) != string(msg) {
		t.Fatal("DPAPI restore failed")
	}
}
