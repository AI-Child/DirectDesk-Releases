package main

import (
	"net/netip"
	"strings"

	"github.com/netbirdio/netbird/client/embed"
	"github.com/netbirdio/netbird/client/internal/peer"
)

type peerPath struct {
	direct                                         bool
	localEndpoint, remoteEndpoint, relay, protocol string
}

func connectedPath(status peer.FullStatus, b binding) (peerPath, bool) {
	for _, p := range status.Peers {
		if p.PubKey != b.key || parseIP(p.IP) != b.ip || p.ConnStatus != peer.StatusConnected {
			continue
		}
		if !p.Relayed {
			return peerPath{direct: true, localEndpoint: p.LocalIceCandidateEndpoint, remoteEndpoint: p.RemoteIceCandidateEndpoint}, true
		}
		path := peerPath{relay: p.RelayServerAddress}
		for _, s := range status.Relays {
			if path.relay == "" || s.URI != path.relay || s.Err != nil {
				continue
			}
			switch strings.ToLower(s.Transport) {
			case "quic":
				path.protocol = "quic"
			case "ws", "websocket":
				path.protocol = "ws"
			}
			break
		}
		return path, true
	}
	return peerPath{}, false
}

func observedPeerPath(network *embed.Client, b binding) (peerPath, bool) {
	status, err := network.Status()
	if err != nil {
		return peerPath{}, false
	}
	path, ok := connectedPath(status, b)
	return path, ok && network.DesktopPathMatches(b.ip, b.key, path.direct)
}

func parseIP(s string) netip.Addr {
	if a, err := netip.ParseAddr(s); err == nil {
		return a
	}
	p, err := netip.ParsePrefix(s)
	if err != nil {
		return netip.Addr{}
	}
	return p.Addr()
}
