package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestDesktopReadyRequiresServiceReply(t *testing.T) {
	for _, mode := range []string{"ready", "empty", "incomplete", "wrong status", "redirect", "slow"} {
		t.Run(mode, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.RequestURI() != "/serverinfo" || r.Method != "GET" || r.Header.Get("Authorization") != "" {
					t.Error("unexpected desktop discovery request")
				}
				switch mode {
				case "ready":
					fmt.Fprint(w, "<root status_code=\"200\"><uniqueid>sample</uniqueid></root>")
				case "empty":
					conn, _, err := w.(http.Hijacker).Hijack()
					if err == nil {
						conn.Close()
					}
				case "incomplete":
					fmt.Fprint(w, "<root")
				case "wrong status":
					fmt.Fprint(w, "<root status_code=\"503\"><uniqueid>sample</uniqueid></root>")
				case "redirect":
					http.Redirect(w, r, "/other", http.StatusFound)
				case "slow":
					<-r.Context().Done()
				}
			}))
			defer s.Close()
			ctx, stop := context.WithTimeout(t.Context(), time.Second)
			defer stop()
			endpoint := s.Listener.Addr().(*net.TCPAddr).AddrPort()
			err := readDesktopReady(ctx, new(net.Dialer).DialContext, endpoint)
			if (err == nil) != (mode == "ready") {
				t.Fatalf("mode %s: %v", mode, err)
			}
		})
	}
}

func TestRouteTransitionWakesRetry(t *testing.T) {
	var current atomic.Uint32
	current.Store(uint32(startupPathRelay))
	path := func() desktopStartupPath { return desktopStartupPath(current.Load()) }
	time.AfterFunc(20*time.Millisecond, func() { current.Store(uint32(startupPathDirect)) })
	start := time.Now()
	err := waitForDesktopRetry(t.Context(), path, startupPathRelay, time.Second)
	if err != nil || path() != startupPathDirect || time.Since(start) >= time.Second {
		t.Fatal("negotiated direct route did not wake the retry")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if waitForDesktopRetry(ctx, path, startupPathDirect, time.Second) == nil {
		t.Fatal("ignored cancellation")
	}
}

func TestDesktopProbeCancelsStalledOldRoute(t *testing.T) {
	for _, transition := range []struct {
		from, to desktopStartupPath
	}{
		{startupPathRelay, startupPathDirect},
		{startupPathDirect, startupPathRelay},
	} {
		var current atomic.Uint32
		current.Store(uint32(transition.from))
		path := func() desktopStartupPath { return desktopStartupPath(current.Load()) }
		start := time.Now()
		initial, err := probeDesktopStartup(t.Context(), path, func(ctx context.Context) error {
			timer := time.AfterFunc(20*time.Millisecond, func() { current.Store(uint32(transition.to)) })
			defer timer.Stop()
			<-ctx.Done()
			return ctx.Err()
		})
		if initial != transition.from || err != context.Canceled || time.Since(start) >= time.Second {
			t.Fatalf("old path not released promptly after renegotiation: initial=%v, error=%v", initial, err)
		}
		if err := waitForDesktopRetry(t.Context(), path, initial, time.Second); err != nil {
			t.Fatal(err)
		}
		initial, err = probeDesktopStartup(t.Context(), path, func(context.Context) error { return nil })
		if initial != transition.to || err != nil {
			t.Fatalf("new path never became ready: initial=%v, error=%v", initial, err)
		}
	}
}

func TestDesktopProbeToleratesPendingPath(t *testing.T) {
	var current atomic.Uint32
	current.Store(uint32(startupPathDirect))
	path := func() desktopStartupPath { return desktopStartupPath(current.Load()) }
	_, err := probeDesktopStartup(t.Context(), path, func(ctx context.Context) error {
		current.Store(uint32(startupPathPending))
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * desktopStartupPathPoll):
			current.Store(uint32(startupPathDirect))
			return nil
		}
	})
	if err != nil {
		t.Fatalf("temporary loss of path status canceled a working read: %v", err)
	}
}

func TestDesktopReadyContinuesOnNewlyNegotiatedPath(t *testing.T) {
	var current atomic.Uint32
	current.Store(uint32(startupPathRelay))
	path := func() desktopStartupPath { return desktopStartupPath(current.Load()) }
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "<root status_code=\"200\">")
		w.(http.Flusher).Flush()
		current.Store(uint32(startupPathDirect))
		<-r.Context().Done()
	}))
	defer relay.Close()
	var received atomic.Int32
	direct := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received.Add(1)
		fmt.Fprint(w, "<root status_code=\"200\"><uniqueid>test-desktop</uniqueid></root>")
	}))
	defer direct.Close()
	// Both test transports stand in for two paths to the same peer.
	endpoint := direct.Listener.Addr().(*net.TCPAddr).AddrPort()
	dialer := &net.Dialer{}
	dial := func(ctx context.Context, proto, addr string) (net.Conn, error) {
		if path() == startupPathRelay {
			addr = relay.Listener.Addr().String()
		}
		return dialer.DialContext(ctx, proto, addr)
	}
	probe := func(ctx context.Context) error { return readDesktopReady(ctx, dial, endpoint) }
	ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
	defer cancel()
	initial, err := probeDesktopStartup(ctx, path, probe)
	if initial != startupPathRelay || err == nil {
		t.Fatalf("partial old-route reply was accepted: initial=%v, error=%v", initial, err)
	}
	if err := waitForDesktopRetry(ctx, path, initial, time.Second); err != nil {
		t.Fatal(err)
	}
	initial, err = probeDesktopStartup(ctx, path, probe)
	if initial != startupPathDirect || err != nil || received.Load() != 1 {
		t.Fatalf("newly negotiated route failed: initial=%v, error=%v, requests=%d", initial, err, received.Load())
	}
}
