package main

import (
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/netbirdio/netbird/client/internal/peer"
)

type routeNode struct {
	Kind string `json:"kind"`
	Host string `json:"host,omitempty"`
	Port string `json:"port,omitempty"`
}

// Record public service labels only. Device addresses, keys, credentials and URL paths
// must never enter a trial report, including when a custom management service is used.
func publicRouteNode(raw string) routeNode {
	scheme, rest, ok := strings.Cut(raw, ":")
	switch strings.ToLower(scheme) {
	case "stun", "stuns", "turn", "turns", "rel", "rels", "wss", "https":
	default:
		return routeNode{Kind: "managed"}
	}
	u, err := url.Parse("https://" + strings.TrimPrefix(rest, "//"))
	if !ok || err != nil || u.User != nil {
		return routeNode{Kind: "managed"}
	}
	node := routeNode{Kind: strings.ToLower(scheme)}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if strings.HasSuffix(host, ".netbird.io") {
		node.Host, node.Port = host, u.Port()
	}
	return node
}

func writeTrialRouteReport(status peer.FullStatus, bindings map[string]binding) {
	if os.Getenv("DIRECTDESK_ROUTE_DIAGNOSTICS") != "1" || os.Getenv("DIRECTDESK_SESSION_EGRESS4") == "" {
		return
	}
	data, err := os.UserCacheDir()
	if err != nil {
		return
	}
	type probe struct {
		routeNode
		Responded bool   `json:"responded"`
		Transport string `json:"transport,omitempty"`
	}
	type pair struct {
		Mode  string    `json:"mode"`
		Relay routeNode `json:"relay"`
	}
	report := struct {
		AtUTC    time.Time `json:"atUTC"`
		Services []probe   `json:"services"`
		Pairs    []pair    `json:"pairs"`
	}{AtUTC: time.Now().UTC()}
	for _, s := range status.Relays {
		transport := strings.ToLower(s.Transport)
		switch transport {
		case "quic", "websocket", "ws":
		default:
			transport = ""
		}
		report.Services = append(report.Services, probe{publicRouteNode(s.URI), s.Err == nil, transport})
	}
	for _, p := range status.Peers {
		if p.ConnStatus != peer.StatusConnected {
			continue
		}
		for _, b := range bindings {
			if b.ip != parseIP(p.IP) || b.key != p.PubKey {
				continue
			}
			mode := "P2P"
			if p.Relayed {
				mode = "Relayed"
			}
			report.Pairs = append(report.Pairs, pair{mode, publicRouteNode(p.RelayServerAddress)})
			break
		}
	}
	folder := filepath.Join(data, "DirectDesk")
	// The normal client already owns this directory. Keep just the latest report.
	tmp, err := os.CreateTemp(folder, ".route-trial-")
	if err != nil {
		return
	}
	name := tmp.Name()
	defer os.Remove(name)
	err = json.NewEncoder(tmp).Encode(report)
	if closeErr := tmp.Close(); err == nil && closeErr == nil {
		_ = os.Rename(name, filepath.Join(folder, "last-route-trial.json"))
	}
}
