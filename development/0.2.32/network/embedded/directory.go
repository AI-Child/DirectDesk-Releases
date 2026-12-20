package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"time"
)

const cloud = "https://api.netbird.io:443"
const devicePrefix = "directdesk-"

var cloudHTTP = &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

type device struct {
	Kind           string `json:"kind,omitempty"`
	ID             string `json:"id"`
	Name           string `json:"name"`
	Online         bool   `json:"online"`
	LoginExpired   bool   `json:"loginExpired,omitempty"`
	PairingAddress string `json:"pairingAddress,omitempty"`
	Route          string `json:"route,omitempty"`
	LatencyMS      int    `json:"latencyMs,omitempty"`
}

type directoryPeer struct {
	OS               string `json:"os"`
	ID               string `json:"id"`
	Owner            string `json:"user_id"`
	Hostname         string `json:"hostname"`
	Name             string `json:"name"`
	IP               string `json:"ip"`
	DNSLabel         string `json:"dns_label"`
	Connected        bool   `json:"connected"`
	ApprovalRequired bool   `json:"approval_required"`
	LoginExpired     bool   `json:"login_expired"`
}

type binding struct {
	ip    netip.Addr
	key   string
	alias netip.Addr
}

func measureMissingRTT(parent context.Context, network streamNetwork, devices []device, bindings map[string]binding) {
	if network == nil {
		return
	}
	ctx, cancel := context.WithTimeout(parent, 650*time.Millisecond)
	defer cancel()
	var group sync.WaitGroup
	attempted := 0
	for i := range devices {
		d := &devices[i]
		b, ok := bindings[d.ID]
		if !ok || !d.Online || d.Route == "" || d.LatencyMS > 0 || !streamOverlayIP(b.ip) {
			continue
		}
		if attempted == 4 {
			break
		}
		attempted++
		group.Go(func() { d.LatencyMS = peerRTT(ctx, network, b.ip) })
	}
	group.Wait()
}

func checkLocalRegistration(owner string, local netip.Addr, peers []directoryPeer) error {
	if owner == "" || local.Is6() {
		return errLocalRegistration
	}
	if !local.IsValid() {
		return errLocalRegistrationPending
	}
	found := false
	for _, p := range peers {
		ip, err := netip.ParseAddr(p.IP)
		if err != nil || ip != local {
			continue
		}
		if found || p.Owner != owner || p.ID == "" || p.LoginExpired || p.ApprovalRequired {
			return errLocalRegistration
		}
		found = true
	}
	if !found {
		return errLocalRegistrationPending
	}
	return nil
}

// A directory can reject the bearer without knowing whether the issuer has
// revoked the refresh grant. Keep these separate from outages: neither error
// permits a grace period for an existing stream.
var (
	errDirectoryUnauthorized = errors.New("设备目录未接受当前访问凭据。")
	errDirectoryForbidden    = errors.New("设备目录尚未允许访问。")
	errOwnerUnconfirmed      = errors.New("账号服务暂未返回完整的账号信息。")
)

func directoryRejected(err error) bool {
	// A malformed owner reply must close access without discarding an
	// already rotated grant or permitting the stale-directory grace period.
	return errors.Is(err, errDirectoryUnauthorized) || errors.Is(err, errDirectoryForbidden) ||
		errors.Is(err, errOwnerUnconfirmed)
}

func readAPI(ctx context.Context, token, path string, out any) error {
	return readAPIAt(ctx, cloud, token, path, out)
}

func readAPIAt(ctx context.Context, management, token, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, "GET", management+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := cloudHTTP.Do(req)
	if err != nil {
		if isTemporaryNetworkError(err) {
			return errTemporarilyUnavailable
		}
		return errors.New("账号服务连接失败，请检查网络。")
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return errDirectoryUnauthorized
	}
	if resp.StatusCode == http.StatusForbidden {
		return errDirectoryForbidden
	}
	if resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 && resp.StatusCode < 600 {
		return errTemporarilyUnavailable
	}
	if resp.StatusCode != http.StatusOK {
		return errors.New("账号服务未允许读取设备目录。")
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, (8<<20)+1))
	if isTemporaryNetworkError(err) {
		return errTemporarilyUnavailable
	}
	if err != nil || len(data) > 8<<20 || json.Unmarshal(data, out) != nil {
		if path == "/api/users/current" {
			return errOwnerUnconfirmed
		}
		return errors.New("无法核验设备目录响应。")
	}
	return nil
}

func currentOwner(ctx context.Context, token string) (string, error) {
	return currentOwnerAt(ctx, cloud, token)
}

func currentOwnerAt(ctx context.Context, management, token string) (string, error) {
	var user struct {
		ID      string `json:"id"`
		Blocked bool   `json:"is_blocked"`
		Pending bool   `json:"pending_approval"`
	}
	err := readAPIAt(ctx, management, token, "/api/users/current", &user)
	if err != nil {
		return "", err
	}
	if user.Blocked || user.Pending {
		return "", errors.New("账号服务未确认当前用户，无法加载设备。")
	}
	if strings.TrimSpace(user.ID) == "" {
		return "", errOwnerUnconfirmed
	}
	return user.ID, nil
}

// A device label describes the application, never the owner. Ownership comes
// from the management API. Live access additionally binds the assigned IP and
// management DNS label to the peer's key in the current encrypted network map.
func deviceKind(osName, label string) string {
	system := strings.ToLower(osName)
	switch {
	case strings.Contains(system, "windows"):
		return "computer"
	case strings.Contains(system, "tvos") || strings.Contains(system, "android tv"):
		return "tv"
	case strings.Contains(system, "ipados") || strings.Contains(system, "tablet"):
		return "tablet"
	case strings.HasPrefix(label, "phone-") || strings.Contains(system, "android") || strings.Contains(system, "ios") || strings.Contains(system, "harmony"):
		return "phone"
	case system == "" || strings.Contains(system, "linux") || strings.Contains(system, "darwin") || strings.Contains(system, "mac"):
		return "computer"
	default:
		return "other"
	}
}

func ownedDevices(owner string, self netip.Addr, peers []directoryPeer, lookup func(netip.Addr) (string, string)) ([]device, map[string]binding) {
	list := make([]device, 0)
	binds := make(map[string]binding)
	ipCount := make(map[netip.Addr]int)
	idCount := make(map[string]int)
	for _, p := range peers {
		ip, err := netip.ParseAddr(p.IP)
		if err == nil {
			ipCount[ip]++
		}
		idCount[p.ID]++
	}
	for _, p := range peers {
		ip, err := netip.ParseAddr(p.IP)
		if owner == "" || p.Owner != owner || p.ID == "" || len(p.ID) > 256 || idCount[p.ID] != 1 || err != nil || !ip.Is4() || !ip.IsGlobalUnicast() || ip == self || ipCount[ip] != 1 || p.ApprovalRequired {
			continue
		}
		if !strings.HasPrefix(strings.ToLower(p.Hostname), devicePrefix) {
			continue
		}
		label := strings.TrimPrefix(strings.ToLower(p.Hostname), devicePrefix)
		if label == "" {
			continue
		}
		if p.LoginExpired {
			// Keep the owner's device visible, with no network or pairing binding.
			list = append(list, device{ID: p.ID, Name: label, Kind: deviceKind(p.OS, label), LoginExpired: true})
			continue
		}
		key, fqdn := lookup(ip)
		// /api/peers emits a full DNS name when a domain is configured.
		actual := strings.TrimSuffix(strings.ToLower(fqdn), ".")
		expected := strings.TrimSuffix(strings.ToLower(p.DNSLabel), ".")
		if !strings.Contains(expected, ".") {
			actual, _, _ = strings.Cut(actual, ".")
		}
		online := p.Connected && expected != "" && expected == actual && key != ""
		list = append(list, device{ID: p.ID, Name: label, Kind: deviceKind(p.OS, label), Online: online})
		if online {
			binds[p.ID] = binding{ip: ip, key: key}
		}
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].Name == list[j].Name {
			return list[i].ID < list[j].ID
		}
		return list[i].Name < list[j].Name
	})
	return list, binds
}

// Retain collisions until the account network is torn down. A pending PIN
// must never become attributable to a different device during this session.
func bindAliases(devices []device, bindings map[string]binding, history map[netip.Addr]string) {
	counts := make(map[netip.Addr]int)
	for id, b := range bindings {
		b.alias = pairingAddress(b.key)
		bindings[id] = b
		if !b.alias.IsValid() {
			continue
		}
		counts[b.alias]++
		identity := id + "\x00" + b.key
		if previous, used := history[b.alias]; used && previous != identity {
			history[b.alias] = ""
		} else {
			history[b.alias] = identity
		}
	}
	for i := range devices {
		d := &devices[i]
		b, exists := bindings[d.ID]
		if !exists {
			continue
		}
		if !b.alias.IsValid() || counts[b.alias] != 1 || history[b.alias] == "" {
			d.Online = false
			delete(bindings, d.ID)
			continue
		}
		d.PairingAddress = b.alias.String()
	}
}
