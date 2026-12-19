package main

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"
)

type desktopStartupPath uint8

const (
	startupPathPending desktopStartupPath = iota
	startupPathDirect
	startupPathRelay
)

const desktopStartupPathPoll = 100 * time.Millisecond

// A response still outstanding on the old path cannot establish readiness
// for a path that has since been negotiated. Let pending discovery continue
// until it resolves to a known different path or the attempt expires.
func probeDesktopStartup(parent context.Context, path func() desktopStartupPath, probe func(context.Context) error) (desktopStartupPath, error) {
	initial := path()
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	if initial != startupPathPending {
		go func() {
			tick := time.NewTicker(desktopStartupPathPoll)
			defer tick.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-tick.C:
					if negotiatedPathChanged(path(), initial) {
						cancel()
						return
					}
				}
			}
		}()
	}
	err := probe(ctx)
	if err != nil {
		return initial, err
	}
	if negotiatedPathChanged(path(), initial) && initial != startupPathPending {
		return initial, context.Canceled
	}
	return initial, ctx.Err()
}

func negotiatedPathChanged(current, previous desktopStartupPath) bool {
	return current != startupPathPending && current != previous
}

// The forwarding host may accept TCP while its desktop service is still starting.
// Read the same public metadata used during normal discovery. Pairing and launch
// remain on the client's authenticated connection.
func readDesktopReady(ctx context.Context, dial func(context.Context, string, string) (net.Conn, error), endpoint netip.AddrPort) error {
	transport := &http.Transport{DialContext: dial, DisableKeepAlives: true, MaxResponseHeaderBytes: 16384}
	defer transport.CloseIdleConnections()
	client := http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(ctx, "GET", "http://"+endpoint.String()+"/serverinfo", nil)
	if err != nil {
		return err
	}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("desktop metadata HTTP %d", res.StatusCode)
	}
	const limit = 64 << 10
	body, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil {
		return err
	}
	var info struct {
		XMLName xml.Name `xml:"root"`
		Status  string   `xml:"status_code,attr"`
		ID      string   `xml:"uniqueid"`
	}
	if len(body) > limit || xml.Unmarshal(body, &info) != nil || info.Status != "200" || strings.TrimSpace(info.ID) == "" {
		return fmt.Errorf("incomplete desktop metadata")
	}
	return nil
}

// After an unsuccessful read, renegotiation may make the selected route usable
// before the normal retry interval expires. Only inspect the already-bound peer.
func waitForDesktopRetry(ctx context.Context, path func() desktopStartupPath, previous desktopStartupPath, interval time.Duration) error {
	deadline := time.NewTimer(interval)
	defer deadline.Stop()
	tick := time.NewTicker(desktopStartupPathPoll)
	defer tick.Stop()
	for {
		if ctx.Err() != nil || negotiatedPathChanged(path(), previous) {
			return ctx.Err()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return nil
		case <-tick.C:
		}
	}
}
