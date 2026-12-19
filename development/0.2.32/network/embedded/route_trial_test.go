package main

import "testing"

func TestPublicRouteNode(t *testing.T) {
	for input, want := range map[string]routeNode{
		"rels://node.relay.netbird.io:443/secret?token=private": {"rels", "node.relay.netbird.io", "443"},
		"stun:stun.netbird.io:5555":                             {"stun", "stun.netbird.io", "5555"},
		"turn:user:secret@stun.netbird.io:80":                   {Kind: "managed"},
		"stun:192.0.2.3:9999":                                   {Kind: "stun"},
		"rels://private.example/user":                           {Kind: "rels"},
		"other:secret":                                          {Kind: "managed"},
	} {
		if got := publicRouteNode(input); got != want {
			t.Errorf("service label = %#v, wanted %#v", got, want)
		}
	}
}
