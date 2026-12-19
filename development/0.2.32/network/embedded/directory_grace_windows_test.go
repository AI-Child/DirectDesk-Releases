package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/netbirdio/netbird/client/embed"
	"github.com/netbirdio/netbird/client/internal/auth"
)

func mockDirectoryReadStatus(t *testing.T, status int) {
	t.Helper()
	previous := cloudHTTP
	cloudHTTP = &http.Client{Transport: tokenTransport(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodGet || req.URL.Path != "/api/peers" ||
			req.Header.Get("Authorization") != "Bearer "+recoveryAccess {
			t.Fatal("unexpected request in the isolated directory incident")
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	})}
	t.Cleanup(func() { cloudHTTP = previous })
}

func directoryTestStream() *streamForwarder {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	close(done)
	return &streamForwarder{ctx: ctx, cancel: cancel, done: done}
}

func TestDirectoryGraceRetainsOriginalDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mockDirectoryReadStatus(t, http.StatusServiceUnavailable)
		f := directoryTestStream()
		now := time.Now()
		l := link{
			ctx: t.Context(), client: new(embed.Client), validUntil: now.Add(18 * time.Second),
			token:   sessionToken{Owner: "fixture-owner", Access: recoveryAccess, Expires: now.Add(time.Minute)},
			viewers: map[string]controllerSession{"previous-viewer": {forwarder: f}},
		}
		refresh := func() error { return l.refreshDirectory(&cloudRefresh{}, false) }
		if err := refresh(); !errors.Is(err, errDirectoryDeferred) || f.ctx.Err() != nil || !f.directoryPending.Load() {
			t.Fatalf("temporary failure did not preserve the existing stream with admissions paused: %v", err)
		}
		warning := ""
		l.emit = func(message response) { warning = message.Kind }
		l.reportError(errDirectoryDeferred)
		if warning != "directoryDelayed" || l.client == nil {
			t.Fatal("the retained session was closed instead of emitting a delay notice")
		}
		time.Sleep(12 * time.Second)
		if err := refresh(); !errors.Is(err, errDirectoryDeferred) {
			t.Fatalf("a second transient failure dropped the previously authorized stream early: %v", err)
		}
		time.Sleep(6 * time.Second)
		synctest.Wait()
		if f.ctx.Err() == nil {
			t.Fatal("retries extended the deadline of the old verification")
		}
		if err := refresh(); !errors.Is(err, errTemporarilyUnavailable) || len(l.viewers) != 0 {
			t.Fatalf("expired directory was not cleared: %v", err)
		}
	})
}

func TestDirectoryGraceEndsOnlyOnFreshVerification(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := directoryTestStream()
		defer f.Close()
		grace := beginDirectoryGrace(time.Now().Add(15*time.Second), []*streamForwarder{f}, nil)
		time.Sleep(4 * time.Second)
		if !grace.finish(true) || f.directoryPending.Load() {
			t.Fatal("verified directory did not restore admissions")
		}
		time.Sleep(20 * time.Second)
		if f.ctx.Err() != nil {
			t.Fatal("the superseded expiry stopped an already reverified stream")
		}
	})
}

func TestDirectoryGraceWhenRefreshEndpointIsUnavailable(t *testing.T) {
	for _, phoneOnly := range []bool{false, true} {
		name := "desktop"
		if phoneOnly {
			name = "phone"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				previousHTTP := cloudHTTP
				defer func() { cloudHTTP = previousHTTP }()
				attempts := 0
				cloudHTTP = &http.Client{Transport: tokenTransport(func(req *http.Request) (*http.Response, error) {
					attempts++
					if req.Method != http.MethodPost || req.URL.String() != "https://issuer.invalid/token" {
						t.Fatal("directory requested while the issuer was unavailable")
					}
					return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: io.NopCloser(strings.NewReader("{}"))}, nil
				})}
				now := time.Now()
				original := sessionToken{Owner: "fixture-owner", Access: recoveryAccess, Refresh: "issuer-grant", Expires: now.Add(8 * time.Second)}
				l := link{ctx: t.Context(), client: new(embed.Client), validUntil: original.Expires, token: original}
				var session context.Context
				if phoneOnly {
					phone, cancel := context.WithCancel(t.Context())
					defer cancel()
					l.phoneView = &phoneViewSession{cancel: cancel, finished: make(chan struct{})}
					l.phoneView.sharing.Store(true)
					session = phone
				} else {
					f := directoryTestStream()
					defer f.Close()
					l.viewers = map[string]controllerSession{"active": {forwarder: f}}
					session = f.ctx
				}
				refresh := func() error {
					return l.refreshDirectory(&cloudRefresh{getProvider: func(context.Context) (*auth.PKCEAuthProviderConfig, error) {
						return &auth.PKCEAuthProviderConfig{ClientID: "fixture", TokenEndpoint: "https://issuer.invalid/token"}, nil
					}}, false)
				}
				for range 2 {
					if e := refresh(); !errors.Is(e, errDirectoryDeferred) || session.Err() != nil || l.token != original || l.pendingRenewal != nil {
						t.Fatalf("a temporary issuer failure interrupted an authorized session or changed its grant: %v", e)
					}
					time.Sleep(3 * time.Second)
				}
				if attempts != 2 || l.directoryGrace == nil || !l.directoryGrace.deadline.Equal(original.Expires) {
					t.Fatal("renewal retries changed the effective lifetime of the existing session")
				}
				time.Sleep(2 * time.Second)
				synctest.Wait()
				if session.Err() == nil {
					t.Fatal("session survived the last verified deadline without new authority")
				}
			})
		})
	}
}

func TestDirectoryGraceAfterVerifiedRotation(t *testing.T) {
	for _, status := range []int{http.StatusServiceUnavailable, http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				previous := cloudHTTP
				defer func() { cloudHTTP = previous }()
				const newAccess = "rotated-access"
				peers, renewals := 0, 0
				cloudHTTP = &http.Client{Transport: tokenTransport(func(req *http.Request) (*http.Response, error) {
					code, body := http.StatusOK, `{}`
					switch req.URL.Path {
					case "/token":
						renewals++
						body = `{"access_token":"rotated-access","refresh_token":"rotated-grant","expires_in":3600,"token_type":"Bearer"}`
					case "/api/users/current":
						if req.Header.Get("Authorization") != "Bearer "+newAccess {
							t.Fatal("owner was not verified with the renewed token")
						}
						body = `{"id":"fixture-owner"}`
					case "/api/peers":
						peers++
						if req.Header.Get("Authorization") == "Bearer "+recoveryAccess {
							code = http.StatusUnauthorized
						} else if req.Header.Get("Authorization") == "Bearer "+newAccess {
							code = status
						} else {
							t.Fatal("directory requested with an unexpected credential")
						}
					default:
						t.Fatal("unexpected account request")
					}
					return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body))}, nil
				})}
				deadline := time.Now().Add(10 * time.Second)
				streams := [3]*streamForwarder{directoryTestStream(), directoryTestStream(), directoryTestStream()}
				l := link{ctx: t.Context(), client: new(embed.Client), validUntil: deadline, sessionOnly: true,
					token:   sessionToken{Owner: "fixture-owner", Access: recoveryAccess, Refresh: "old-grant", Expires: time.Now().Add(time.Hour)},
					viewers: map[string]controllerSession{}}
				for i, stream := range streams {
					defer stream.Close()
					l.viewers[string(rune('a'+i))] = controllerSession{forwarder: stream}
				}
				refresh := &cloudRefresh{getProvider: func(context.Context) (*auth.PKCEAuthProviderConfig, error) {
					return &auth.PKCEAuthProviderConfig{ClientID: "fixture", TokenEndpoint: "https://issuer.invalid/token"}, nil
				}}
				err := l.refreshDirectory(refresh, false)
				if renewals != 1 || peers != 2 || l.token.Access != newAccess {
					t.Fatalf("fixture did not complete owner-verified rotation: renewals=%d peers=%d err=%v", renewals, peers, err)
				}
				if status != http.StatusServiceUnavailable {
					if err == nil || errors.Is(err, errDirectoryDeferred) || l.directoryGrace != nil {
						t.Fatalf("fresh authorization rejection was deferred: %v", err)
					}
					for i, stream := range streams {
						if stream.ctx.Err() == nil {
							t.Fatalf("fresh authorization rejection did not close stream %d", i)
						}
					}
					return
				}
				if !errors.Is(err, errDirectoryDeferred) || l.directoryGrace == nil || !l.directoryGrace.deadline.Equal(deadline) {
					t.Fatalf("temporary failure after verified rotation changed the existing authority: %v", err)
				}
				for i, stream := range streams {
					if stream.ctx.Err() != nil || !stream.directoryPending.Load() {
						t.Fatalf("temporary failure closed stream %d or left new admissions open", i)
					}
				}
				time.Sleep(time.Until(deadline))
				synctest.Wait()
				for i, stream := range streams {
					if stream.ctx.Err() == nil {
						t.Fatalf("stream %d survived its original verification deadline", i)
					}
				}
			})
		})
	}
}

func TestDirectoryGraceDoesNotKeepUnacceptedPhoneInvitation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	l := link{ctx: t.Context(), validUntil: time.Now().Add(time.Minute),
		phoneView: &phoneViewSession{cancel: cancel, finished: make(chan struct{})}}
	if l.keepVerifiedDirectory() || ctx.Err() == nil {
		t.Fatal("a phone invitation still awaiting consent was treated as an active session")
	}
}

func TestDirectoryGraceStopsOnExplicitRejection(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			mockDirectoryReadStatus(t, status)
			f := directoryTestStream()
			l := link{
				ctx: t.Context(), client: new(embed.Client), validUntil: time.Now().Add(time.Minute),
				token:   sessionToken{Owner: "fixture-owner", Access: recoveryAccess, Expires: time.Now().Add(time.Minute)},
				viewers: map[string]controllerSession{"previous-viewer": {forwarder: f}},
			}
			err := l.refreshDirectory(&cloudRefresh{}, false)
			if err == nil || errors.Is(err, errDirectoryDeferred) || f.ctx.Err() == nil || l.directoryGrace != nil {
				t.Fatalf("an account denial kept the previous stream alive: %v", err)
			}
		})
	}
}

func TestDirectoryGraceKeepsExistingTCPAndDefersNewFlows(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	f := &streamForwarder{ctx: ctx, cancel: cancel, target: netip.MustParseAddr("127.0.0.1"),
		resources: make(map[io.Closer]bool), tcpSlots: make(chan struct{}, 4),
		sourceFor: func(ip netip.Addr) (netip.Addr, bool) { return ip, ip.IsLoopback() },
		dial: func(context.Context, string, string, netip.Addr) (net.Conn, error) {
			left, right := net.Pipe()
			go func() {
				defer right.Close()
				_, _ = io.Copy(right, right)
			}()
			return left, nil
		}}
	done := make(chan struct{})
	go func() { f.acceptTCP(listener, 47989); close(done) }()
	defer func() {
		cancel()
		_ = listener.Close()
		<-done
		f.closeSockets()
		f.workers.Wait()
	}()
	connect := func() net.Conn {
		c, e := net.DialTimeout("tcp4", listener.Addr().String(), time.Second)
		if e != nil {
			t.Fatal(e)
		}
		_ = c.SetDeadline(time.Now().Add(time.Second))
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	echo := func(c net.Conn) {
		if _, e := io.WriteString(c, "ping"); e != nil {
			t.Fatal(e)
		}
		var reply [4]byte
		if _, e := io.ReadFull(c, reply[:]); e != nil || string(reply[:]) != "ping" {
			t.Fatalf("existing forwarding did not echo: %v", e)
		}
	}
	first := connect()
	echo(first)
	grace := beginDirectoryGrace(time.Now().Add(8*time.Second), []*streamForwarder{f}, nil)
	defer grace.finish(false)
	echo(first)
	newFlow := connect()
	var reply [1]byte
	if _, err := newFlow.Read(reply[:]); !errors.Is(err, io.EOF) {
		t.Fatalf("an unverified new flow was not closed: %v", err)
	}
	if !grace.finish(true) {
		t.Fatal("valid refresh did not restore new flows")
	}
	echo(connect())
}
