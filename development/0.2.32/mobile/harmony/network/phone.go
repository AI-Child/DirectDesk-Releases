package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/netbirdio/netbird/client/embed"
	"github.com/netbirdio/netbird/client/internal/peer"
)

var compiledPhoneDeployment string

var manager = func() string {
	if compiledPhoneDeployment == "" {
		return "https://api.netbird.io"
	}
	deployment := strings.TrimPrefix(compiledPhoneDeployment, "DirectDesk-account-origin:")
	origin, _, _ := strings.Cut(deployment, "|")
	return origin
}()

var accountHTTP = &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
var errUnavailable = errors.New("management-unavailable")

// Reject the current network operation without revoking the saved account.
// Never use cached peers on a rejected grant, even if the next request times out.
var errAccess = errors.New("network-access-unconfirmed")
var errAccount = errors.New("reauth")
var errRoute = errors.New("route-unavailable")
var errStarting = errors.New("network-start")
var errIdentity = errors.New("peer-identity")
var errMissingLocalPeer = fmt.Errorf("%w: missing local peer", errIdentity)

// Only fixed diagnostic labels leave the native module. Upstream errors can contain addresses or credentials.
type startupLog struct {
	mu     sync.Mutex
	last   string
	stages []string
	path   string
}

func startupCategory(message string) string {
	text := strings.ToLower(message)
	if strings.Contains(text, "permission denied") || strings.Contains(text, "operation not permitted") {
		for _, item := range []struct{ word, label string }{
			{"resolv.conf", "resolver"}, {"netlink", "interface"}, {"firewall", "filter"}, {"nftable", "filter"}, {"iptables", "filter"},
			{"/etc/", "systemfile"}, {"/proc/", "systeminfo"}, {"/var/", "systempath"}, {"/sys/", "systeminfo"},
			{"machine-id", "systeminfo"}, {"state file", "statefile"}, {"raw socket", "rawsocket"}, {"socket", "socket"},
			{"mkdir", "directory"}, {"listen", "listen"}, {"login", "login"}, {"dial", "dial"},
		} {
			if strings.Contains(text, item.word) {
				return "permission" + item.label
			}
		}
	}
	for _, item := range []struct{ word, label string }{
		{"permission denied", "permission"}, {"operation not permitted", "permission"}, {"no such file", "path"},
		{"read-only file system", "storage"}, {"unauthenticated", "identity"}, {"invalid token", "identity"},
		{"certificate", "tls"}, {"failed to create firewall", "filter"}, {"netlink", "interface"},
		{"unknown service", "management"}, {"no such host", "dns"}, {"network is unreachable", "route"},
		{"deadline exceeded", "timeout"}, {"connection refused", "refused"}} {
		if strings.Contains(text, item.word) {
			return item.label
		}
	}
	return ""
}

// Summarize startup failures using a fixed vocabulary. Provider text, credentials,
// addresses and device identifiers are never written to disk.
func startupWords(line string) string {
	text := strings.ToLower(line)
	words := []string{}
	for _, term := range []string{"auth client", "login", "management", "signal", "grpc", "server key", "dial", "transport", "handshake", "tls", "timeout", "retry", "system info", "interface", "address", "bind", "wireguard", "device", "netlinkrib", "netlink", "route", "network monitor", "firewall", "nft", "iptables", "watch", "monitor", "default", "permission", "resolver", "dns", "state file", "socket", "listen", "create", "open", "context canceled", "deadline", "engine", "ice", "stun", "relay", "userspace", "start", "ready", "offline", "idle", "registration", "header", "unauthenticated", "permissiondenied", "unavailable", "transientfailure", "connecting", "connected", "websocket", "proxy", "certificate", "refused", "lookup", "no such host", "no route", "reset", "eof", "no registration", "unimplemented", "invalid", "unknown", "authentication", "wait for signal stream"} {
		if strings.Contains(text, term) {
			words = append(words, term)
		}
	}
	return strings.Join(words, " ")
}
func (l *startupLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	line := strings.ToLower(string(p))
	if tag := startupWords(line); tag != "" && (strings.Contains(line, "signal") || strings.Contains(line, "permission denied") || strings.Contains(line, "dial") || strings.Contains(line, "registrat")) && (len(l.stages) == 0 || l.stages[len(l.stages)-1] != tag) {
		if len(l.stages) >= 32 {
			l.stages = l.stages[1:]
		}
		l.stages = append(l.stages, tag)
	}
	if value := startupCategory(string(p)); value != "" {
		l.last = value
	}
	return len(p), nil
}
func (l *startupLog) failure(stage string, err error) error {
	cause := startupCategory(err.Error())
	l.mu.Lock()
	last := l.last
	stages := strings.Join(l.stages, " ")
	if l.path != "" {
		_ = os.WriteFile(l.path, []byte("terminal: "+startupWords(err.Error())+"\n"+strings.Join(l.stages, "\n")), 0600)
	}
	l.mu.Unlock()
	if strings.Contains(stages, "wait for signal stream") && cause == "timeout" {
		cause = "signaltimeout"
	}
	if cause == "" {
		if last != "" {
			cause = last
		}
	}
	if cause == "" {
		cause = "unavailable"
	}
	return errors.New("startup/" + stage + "/" + cause)
}

type phonePeer struct {
	ID        string `json:"id"`
	Owner     string `json:"user_id"`
	IP        string `json:"ip"`
	Hostname  string `json:"hostname"`
	DNS       string `json:"dns_label"`
	Connected bool   `json:"connected"`
	Pending   bool   `json:"approval_required"`
	Expired   bool   `json:"login_expired"`
}
type phoneAccount struct {
	rosterMu     sync.RWMutex
	pathRoster   []phonePeer
	pathRosterAt time.Time
	personal     personalReplica
	engine       *embed.Client
	dir, owner   string
	localID      string
	local        netip.Addr
	grant        *phoneGrantLease
	ctx          context.Context
	route        *streamForwarder
	streamPath   *phoneStreamReadings
	selected     string
	key          string
}

// binding is shared with the Windows desktop-path trial implementation.
type binding struct {
	ip    netip.Addr
	key   string
	alias netip.Addr
}

var phone struct {
	sync.Mutex
	current *phoneAccount
}

func readDirectory(ctx context.Context, token, path string, result any) error {
	req, err := http.NewRequestWithContext(ctx, "GET", manager+path, nil)
	if err != nil {
		return errUnavailable
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := accountHTTP.Do(req)
	if err != nil {
		return errUnavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode == 401 || resp.StatusCode == 403 {
		return errAccess
	}
	if resp.StatusCode != 200 {
		return errUnavailable
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, (8<<20)+1))
	if err != nil || len(data) > 8<<20 || json.Unmarshal(data, result) != nil {
		return errUnavailable
	}
	return nil
}
func readPhoneRoster(ctx context.Context, token string) ([]phonePeer, error) {
	var peers []phonePeer
	if err := readDirectory(ctx, token, "/api/peers", &peers); err != nil {
		return nil, err
	}
	return peers, nil
}
func (a *phoneAccount) roster(ctx context.Context) ([]phonePeer, error) {
	grant := a.grant.current()
	if grant == nil {
		return nil, errAccess
	}
	peers, err := readPhoneRoster(ctx, grant.token)
	current := a.grant.current()
	if current == nil {
		return nil, errAccess
	}
	if current != grant {
		peers, err = readPhoneRoster(ctx, current.token)
		if a.grant.current() != current {
			return nil, errUnavailable
		}
	}
	if errors.Is(err, errAccess) {
		a.invalidateRoster()
	}
	return peers, err
}
func rosterPeer(peers []phonePeer, owner string, id string, ip netip.Addr) (phonePeer, error) {
	var match phonePeer
	count := 0
	for _, p := range peers {
		if p.IP == ip.String() {
			count++
			match = p
		}
	}
	if count == 0 && id == "" {
		return phonePeer{}, errMissingLocalPeer
	}
	if count != 1 || match.Owner != owner || match.Pending || match.Expired || match.ID == "" || !strings.HasPrefix(strings.ToLower(match.Hostname), "directdesk-") {
		return phonePeer{}, errIdentity
	}
	if id != "" && (id != match.ID || !match.Connected) {
		return phonePeer{}, errIdentity
	}
	return match, nil
}

func waitForPhoneRegistration(ctx context.Context, owner string, local netip.Addr,
	read func(context.Context) ([]phonePeer, error)) ([]phonePeer, error) {
	// The management engine can register before its device directory shows us.
	// Only startup retries this absence. Live roster checks remain fail-closed.
	for attempt := 0; ; attempt++ {
		peers, err := read(ctx)
		if err != nil {
			return nil, err
		}
		_, err = rosterPeer(peers, owner, "", local)
		if err == nil {
			return peers, nil
		}
		if !errors.Is(err, errMissingLocalPeer) {
			return nil, err
		}
		if attempt == 3 {
			return nil, errUnavailable
		}
		select {
		case <-ctx.Done():
			return nil, errUnavailable
		case <-time.After(time.Second):
		}
	}
}
func (a *phoneAccount) target(ctx context.Context, id string) (binding, error) {
	peers, err := a.roster(ctx)
	if ctx.Err() != nil {
		return binding{}, errAccess
	}
	if err != nil {
		return binding{}, err
	}
	return a.targetFromRoster(id, peers)
}
func (a *phoneAccount) targetFromRoster(id string, peers []phonePeer) (binding, error) {
	if _, err := rosterPeer(peers, a.owner, "", a.local); err != nil {
		a.invalidateRoster()
		return binding{}, err
	}
	var ip netip.Addr
	var err error
	for _, p := range peers {
		if p.ID == id {
			if ip.IsValid() {
				return binding{}, errIdentity
			}
			ip, err = netip.ParseAddr(p.IP)
			if err != nil {
				return binding{}, errIdentity
			}
		}
	}
	if ip == a.local || !streamOverlayIP(ip) {
		return binding{}, errIdentity
	}
	p, err := rosterPeer(peers, a.owner, id, ip)
	if err != nil {
		return binding{}, err
	}
	key, fqdn, ok := a.engine.IdentityForIP(ip)
	expected := strings.TrimSuffix(strings.ToLower(p.DNS), ".")
	actual := strings.TrimSuffix(strings.ToLower(fqdn), ".")
	if !strings.Contains(expected, ".") {
		actual, _, _ = strings.Cut(actual, ".")
	}
	alias := pairingAddress(key)
	if !ok || expected == "" || expected != actual || !alias.IsValid() {
		return binding{}, errIdentity
	}
	return binding{ip: ip, key: key, alias: alias}, nil
}
func (a *phoneAccount) closeRoute() {
	if a.route != nil {
		a.route.Close()
		a.route = nil
	}
	a.selected = ""
	a.key = ""
	a.streamPath = nil
}
func (a *phoneAccount) stop() {
	a.grant.stop()
	a.closeRoute()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	_ = a.engine.Stop(ctx)
}
func stopPhone() {
	phone.Lock()
	defer phone.Unlock()
	if phone.current != nil {
		phone.current.stop()
		phone.current = nil
	}
}

// A directory outage may overlap a healthy media stream. Use only a recent
// verified roster and recheck the live peer key. Revocation, expiry and
// identity errors from a successful directory read take effect immediately.
func (a *phoneAccount) activeRoster(ctx context.Context) ([]phonePeer, error) {
	peers, err := a.roster(ctx)
	return a.verifyActiveRoster(ctx, peers, err)
}

func (a *phoneAccount) verifyActiveRoster(ctx context.Context, peers []phonePeer, err error) ([]phonePeer, error) {
	if errors.Is(ctx.Err(), context.Canceled) {
		return nil, ctx.Err()
	}
	if err == nil {
		if _, err := rosterPeer(peers, a.owner, "", a.local); err != nil {
			a.invalidateRoster()
			return nil, err
		}
		a.cacheRoster(peers)
	} else {
		if !errors.Is(err, errUnavailable) || a.grant.current() == nil {
			return nil, err
		}
		a.rosterMu.RLock()
		peers, at := a.pathRoster, a.pathRosterAt
		a.rosterMu.RUnlock()
		if time.Since(at) >= 45*time.Second {
			return nil, err
		}
		return peers, nil
	}
	return peers, nil
}

func (a *phoneAccount) activeTarget(ctx context.Context, id string) (binding, error) {
	peers, err := a.activeRoster(ctx)
	if err != nil {
		return binding{}, err
	}
	return a.targetFromRoster(id, peers)
}

func watchPhone(a *phoneAccount) {
	ticker := time.NewTicker(20 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-a.ctx.Done():
		case <-ticker.C:
		}
		phone.Lock()
		if phone.current != a {
			phone.Unlock()
			return
		}
		grant := a.grant.current()
		if grant == nil {
			a.stop()
			phone.current = nil
			phone.Unlock()
			return
		}
		route, selected := a.route, a.selected
		phone.Unlock()
		if route == nil || selected == "" {
			continue
		}

		// The directory request can take seconds. Keep path reads, disconnects
		// and credential rotation responsive while it is in flight. Commit the
		// result only for the very same account, stream and grant.
		peers, err := readPhoneRoster(a.ctx, grant.token)
		phone.Lock()
		if phone.current != a {
			phone.Unlock()
			return
		}
		if a.route != route || a.selected != selected || a.grant.current() != grant {
			phone.Unlock()
			continue
		}
		if errors.Is(err, errAccess) {
			a.invalidateRoster()
		}
		peers, err = a.verifyActiveRoster(a.ctx, peers, err)
		var b binding
		if err == nil {
			b, err = a.targetFromRoster(selected, peers)
		}
		if err != nil || b.key != a.key || b.ip != route.target {
			a.closeRoute()
		}
		phone.Unlock()
	}
}
func phoneName(dir string) (string, error) {
	path := filepath.Join(dir, "controller-id")
	if b, err := os.ReadFile(path); err == nil {
		if len(b) != 12 {
			return "", errIdentity
		}
		if _, err = hex.DecodeString(string(b)); err != nil {
			return "", errIdentity
		}
		return "directdesk-phone-" + string(b), nil
	} else if !os.IsNotExist(err) {
		return "", err
	}
	var seed [6]byte
	if _, err := rand.Read(seed[:]); err != nil {
		return "", err
	}
	name := hex.EncodeToString(seed[:])
	tmp, err := os.CreateTemp(dir, ".controller-id-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.WriteString(name)
	if err == nil {
		err = tmp.Sync()
	}
	closeErr := tmp.Close()
	if err != nil {
		return "", err
	}
	if closeErr != nil {
		return "", closeErr
	}
	if err = os.Rename(tmp.Name(), path); err != nil {
		return "", err
	}
	return "directdesk-phone-" + name, nil
}

// Called only after the account, local device and target were verified. Mobile
// gets a fresh JWT on account rotation, not on a separate device timer. Allow
// one more rotation for recovery if the management service is temporarily down.
func rotatePhoneGrant(lease *phoneGrantLease, client deviceAuthClient, next *phoneGrant) bool {
	previous := lease.current()
	if previous == nil || next.token == "" || next.token == previous.token {
		return false
	}
	now := time.Now()
	deadline := client.DeviceAuthDeadline()
	if !deadline.IsZero() && !now.Before(deadline) {
		return false // Use normal server registration for an expired device.
	}
	if !lease.set(next) {
		return false
	}
	retryMargin := max(deviceAuthLead, next.expires.Sub(now))
	if deadline.IsZero() || deadline.After(next.expires.Add(retryMargin)) {
		return true
	}
	// Never hold the phone/session lock across an RPC. The engine alone
	// applies the returned deadline. A delayed rejection from an older grant
	// cannot invalidate a newer verified session or undo logout.
	go func() {
		ctx, cancel := context.WithTimeout(lease.ctx, min(deviceAuthWindow, time.Until(deadline), time.Until(next.expires)))
		defer cancel()
		if ctx.Err() != nil || lease.current() != next {
			return
		}
		if deviceAuthRejected(client.ExtendDeviceAuth(ctx, next.token)) {
			lease.mu.Lock()
			defer lease.mu.Unlock()
			if lease.grant == next {
				lease.grant = nil
				lease.cancel()
			}
		}
	}()
	return true
}

func startPhone(dir, token string, until time.Time) (string, error) {
	phone.Lock()
	defer phone.Unlock()
	if token == "" || len(token) > 32768 || !time.Now().Before(until) || !filepath.IsAbs(dir) {
		return "", errAccess
	}
	dir = filepath.Clean(dir)
	old := phone.current
	if old != nil && old.dir == dir {
		if grant := old.grant.current(); grant != nil && grant.token == token {
			return old.local.String(), nil
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Second)
	defer cancel()
	var owner struct {
		ID      string `json:"id"`
		Blocked bool   `json:"is_blocked"`
		Pending bool   `json:"pending_approval"`
	}
	if err := readDirectory(ctx, token, "/api/users/current", &owner); err != nil {
		return "", err
	}
	if owner.Blocked || owner.Pending {
		return "", errAccount
	}
	if strings.TrimSpace(owner.ID) == "" || len(owner.ID) > 256 {
		return "", errAccess
	}
	next := &phoneGrant{token: token, expires: until}
	if old != nil && old.owner == owner.ID && old.dir == dir && old.grant.current() != nil {
		peers, err := readPhoneRoster(ctx, token)
		if err != nil {
			return "", err
		}
		if self, err := rosterPeer(peers, old.owner, "", old.local); err == nil && self.ID == old.localID {
			if old.route != nil {
				b, targetErr := old.targetFromRoster(old.selected, peers)
				if targetErr != nil || b.key != old.key || b.ip != old.route.target {
					old.closeRoute()
				}
			}
			if rotatePhoneGrant(old.grant, old.engine, next) {
				old.cacheRoster(peers)
				return old.local.String(), nil
			}
		}
	}
	if old != nil {
		old.stop()
		phone.current = nil
	}
	ownerScope := owner.ID
	if compiledPhoneDeployment != "" {
		ownerScope = manager + "\x00" + owner.ID
	}
	hash := sha256.Sum256([]byte(ownerScope))
	scope := filepath.Join(dir, "directdesk-network", hex.EncodeToString(hash[:]))
	if err := os.MkdirAll(scope, 0700); err != nil {
		return "", errStarting
	}
	name, err := phoneName(scope)
	if err != nil {
		return "", errStarting
	}
	port := 0
	eager := false
	diag := &startupLog{path: filepath.Join(dir, "startup-stages.txt")}
	c, err := embed.New(embed.Options{JWTToken: token, DeviceName: name, ManagementURL: manager, ConfigPath: filepath.Join(scope, "engine.json"), DisableClientRoutes: true, BlockInbound: true, BlockLANAccess: true, WireguardPort: &port, LazyConnectionEnabled: &eager, LogOutput: diag, LogLevel: "warn"})
	if err != nil {
		return "", diag.failure("config", err)
	}
	lease := newPhoneGrantLease()
	a := &phoneAccount{engine: c, dir: dir, owner: owner.ID, ctx: lease.ctx, grant: lease}
	// Stop runs on every partial startup as well as logout and normal expiry.
	ok := false
	defer func() {
		if !ok {
			a.stop()
		}
	}()
	if !lease.set(next) {
		return "", errAccess
	}
	if err = c.Start(ctx); err != nil {
		return "", diag.failure("connect", err)
	}
	state, err := c.Status()
	if err != nil {
		return "", diag.failure("status", err)
	}
	raw, _, _ := strings.Cut(state.LocalPeerState.IP, "/")
	if raw == "" {
		return "", errUnavailable
	}
	a.local, err = netip.ParseAddr(raw)
	if err != nil || !streamOverlayIP(a.local) {
		return "", errStarting
	}
	directoryContext, cancelDirectory := context.WithDeadline(ctx, until)
	defer cancelDirectory()
	peers, err := waitForPhoneRegistration(directoryContext, owner.ID, a.local, a.roster)
	if lease.current() == nil {
		return "", errAccess
	}
	if err != nil {
		return "", err
	}
	self, err := rosterPeer(peers, owner.ID, "", a.local)
	if err != nil {
		return "", err
	}
	a.localID = self.ID
	a.personal.dir = filepath.Join(dir, "personal-"+hex.EncodeToString(hash[:]))
	a.cacheRoster(peers)
	go a.syncProfiles()
	phone.current = a
	ok = true
	go watchPhone(a)
	return a.local.String(), nil
}
func openPhoneDesktop(id string) (string, error) {
	phone.Lock()
	defer phone.Unlock()
	a := phone.current
	if a == nil {
		return "", errAccess
	}
	grant := a.grant.current()
	if grant == nil {
		return "", errAccess
	}
	if id == "" || len(id) > 256 {
		return "", errIdentity
	}
	startup, stop := context.WithDeadline(a.ctx, grant.expires)
	defer stop()
	b, err := a.target(startup, id)
	if err != nil {
		return "", err
	}
	address := controllerAddress(b.alias)
	reuse := a.route != nil && a.selected == id && a.key == b.key && a.route.target == b.ip && a.route.ctx.Err() == nil
	if reuse {
		last := a.route.lastVideo.Load()
		if last > 0 && time.Since(desktopStreamClock)-time.Duration(last) < time.Second {
			return address.String(), nil
		}
	} else {
		a.closeRoute()
	}
	path := func() desktopStartupPath {
		if a.engine.DesktopPathMatches(b.ip, b.key, true) {
			return startupPathDirect
		}
		if a.engine.DesktopPathMatches(b.ip, b.key, false) {
			return startupPathRelay
		}
		return startupPathPending
	}
	endpoint := netip.AddrPortFrom(b.ip, streamTCP[1])
	for attempt := 0; ; attempt++ {
		initial, readErr := probeDesktopStartup(startup, path, func(ctx context.Context) error {
			return readDesktopReady(ctx, a.engine.DialContext, endpoint)
		})
		if readErr == nil {
			break
		}
		if startup.Err() != nil {
			return "", errAccess
		}
		if attempt == 2 {
			return "", errRoute
		}
		if waitForDesktopRetry(startup, path, initial, time.Second) != nil {
			return "", errAccess
		}
		current, err := a.target(startup, id)
		if err != nil {
			return "", err
		}
		if current != b {
			return "", errIdentity
		}
	}
	if startup.Err() != nil {
		return "", errAccess
	}
	if reuse {
		return address.String(), nil
	}
	a.route, err = startStreamControllerAt(a.ctx, a.engine, b.ip, address)
	if err != nil {
		return "", errRoute
	}
	a.selected = id
	a.key = b.key
	a.streamPath = new(phoneStreamReadings)
	go a.monitorStream(a.route, b, id, a.streamPath)
	return address.String(), nil
}

// The mobile controller initiates exchanges. Its incoming-network policy stays enabled.
func (a *phoneAccount) syncProfiles() {
	for a.ctx.Err() == nil {
		peers, e := a.roster(a.ctx)
		if e == nil {
			_, e = rosterPeer(peers, a.owner, "", a.local)
			if e == nil {
				a.cacheRoster(peers)
				for _, p := range peers {
					ip, err := netip.ParseAddr(p.IP)
					if err != nil || ip == a.local || !streamOverlayIP(ip) || p.Owner != a.owner || !p.Connected || p.Pending || p.Expired || strings.HasPrefix(strings.ToLower(p.Hostname), "directdesk-phone-") {
						continue
					}
					b, err := a.targetFromRoster(p.ID, peers)
					if err != nil || b.ip != ip {
						continue
					}
					a.personal.exchange(a.ctx, a.engine, ip, func() bool {
						key, _, ok := a.engine.IdentityForIP(ip)
						return a.ctx.Err() == nil && ok && key == b.key
					})
				}
			}
		}
		select {
		case <-a.ctx.Done():
			return
		case <-time.After(25 * time.Second):
		}
	}
}

func (a *phoneAccount) invalidateRoster() {
	a.rosterMu.Lock()
	a.pathRoster, a.pathRosterAt = nil, time.Time{}
	a.rosterMu.Unlock()
}

func (a *phoneAccount) cacheRoster(peers []phonePeer) {
	a.rosterMu.Lock()
	a.pathRoster, a.pathRosterAt = peers, time.Now()
	a.rosterMu.Unlock()
}

// Status belongs to this particular controller/peer pair. The account roster alone
// cannot distinguish relay from direct or supply a peer-to-peer latency measurement.
func phonePaths() string {
	phone.Lock()
	a := phone.current
	phone.Unlock()
	if a == nil || a.ctx.Err() != nil {
		return "{}"
	}
	a.rosterMu.RLock()
	peers, at := a.pathRoster, a.pathRosterAt
	a.rosterMu.RUnlock()
	if time.Since(at) > 60*time.Second {
		return "{}"
	}
	state, err := a.engine.Status()
	if err != nil {
		return "{}"
	}
	type reading struct {
		Route              string `json:"route"`
		RTT                int    `json:"ms"`
		StunChecked        int    `json:"stunChecked"`
		StunAnswered       int    `json:"stunAnswered"`
		HasDirectCandidate bool   `json:"hasDirectCandidate"`
	}
	checked, answered := 0, 0
	for _, relay := range state.Relays {
		uri := strings.ToLower(relay.URI)
		if strings.HasPrefix(uri, "stun:") || strings.HasPrefix(uri, "stuns:") {
			checked++
			if relay.Err == nil {
				answered++
			}
		}
	}
	out := make(map[string]reading)
	type candidate struct {
		id      string
		b       binding
		reading reading
	}
	var batch []candidate
	for _, p := range peers {
		if !p.Connected || p.Owner != a.owner || p.IP == a.local.String() {
			continue
		}
		b, err := a.targetFromRoster(p.ID, peers)
		if err != nil {
			continue
		}
		for _, remote := range state.Peers {
			if remote.PubKey != b.key || remote.ConnStatus != peer.StatusConnected {
				continue
			}
			value := reading{Route: "P2P", StunChecked: checked, StunAnswered: answered, HasDirectCandidate: remote.LocalIceCandidateType != "" && remote.RemoteIceCandidateType != "" && remote.LocalIceCandidateType != "relay" && remote.RemoteIceCandidateType != "relay"}
			if remote.Relayed {
				value.Route = "Relayed"
			} else if remote.Latency > 0 {
				value.RTT = max(1, int(remote.Latency.Milliseconds()))
			}
			out[p.ID] = value
			if value.RTT == 0 && len(batch) < 4 {
				batch = append(batch, candidate{p.ID, b, value})
			}
			break
		}
	}
	ctx, cancel := context.WithTimeout(a.ctx, 650*time.Millisecond)
	defer cancel()
	var wg sync.WaitGroup
	for i := range batch {
		wg.Go(func() { pick := &batch[i]; pick.reading.RTT = peerRTT(ctx, a.engine, pick.b.ip) })
	}
	wg.Wait()
	for _, c := range batch {
		out[c.id] = c.reading
	}
	if a.ctx.Err() != nil {
		return "{}"
	}
	raw, _ := json.Marshal(out)
	return string(raw)
}

type phoneStreamReading struct {
	Route string `json:"route"`
	MS    int    `json:"ms"`
	path  peerPath
	peer  binding
	at    time.Time
	since time.Time
}

type phonePlayerReading struct {
	ms    int
	path  peerPath
	at    time.Time
	since time.Time
}

type phoneStreamReadings struct {
	observed atomic.Pointer[phoneStreamReading]
	player   atomic.Pointer[phonePlayerReading]
}

const phonePathFreshness = 5 * time.Second

func (r *phoneStreamReadings) recordPath(path peerPath, peer binding, probeRTT int, now time.Time) *phoneStreamReading {
	label := "relay"
	if path.direct {
		label = "direct"
	}
	reading := &phoneStreamReading{Route: label, MS: probeRTT, path: path, peer: peer, at: now, since: now}
	if prior := r.observed.Load(); prior != nil && prior.path == path && now.Sub(prior.at) <= phonePathFreshness {
		reading.since = prior.since
	}
	r.observed.Store(reading)
	return reading
}

func (r *phoneStreamReadings) reportPlayer(reading *phoneStreamReading, ms int, now time.Time) {
	// Moonlight's estimate can retain acknowledgements from before a handover.
	// Use the current path probe until the stream has had time to sample this path.
	if ms > 0 && ms <= 60000 && now.Sub(reading.since) >= phonePathFreshness && r.observed.Load() == reading {
		r.player.Store(&phonePlayerReading{ms: ms, path: reading.path, at: now, since: reading.since})
	}
}

func (r *phoneStreamReadings) pathRTT(reading *phoneStreamReading, now time.Time) int {
	if player := r.player.Load(); player != nil && player.path == reading.path && player.since == reading.since && now.Sub(player.at) <= phonePathFreshness {
		return player.ms
	}
	return reading.MS
}

func phoneStreamPath(id string, playerRTT int) string {
	// The UI can read during a join or reconnect without waiting for network I/O.
	if id == "" || !phone.TryLock() {
		return "{}"
	}
	a := phone.current
	if a == nil || a.selected != id || a.route == nil || a.streamPath == nil || a.grant.current() == nil {
		phone.Unlock()
		return "{}"
	}
	route, readings := a.route, a.streamPath
	reading := readings.observed.Load()
	phone.Unlock()
	if reading == nil || route.ctx.Err() != nil || time.Since(reading.at) > phonePathFreshness {
		return "{}"
	}
	path, ok := observedPeerPath(a.engine, reading.peer)
	if !ok || path != reading.path || route.ctx.Err() != nil || readings.observed.Load() != reading {
		return "{}"
	}
	now := time.Now()
	readings.reportPlayer(reading, playerRTT, now)
	response := *reading
	response.MS = readings.pathRTT(reading, now)
	raw, _ := json.Marshal(response)
	return string(raw)
}

// Compare only already negotiated paths to the selected paired receiver.
// A fresh roster and engine identity must continue to agree throughout the trial.
func (a *phoneAccount) monitorStream(route *streamForwarder, b binding, id string, readings *phoneStreamReadings) {
	current := &readings.observed
	defer current.Store(nil)
	health := liveRouteHealth{}
	var review streamRouteReview
	var recovery *desktopRouteRecovery
	var session context.Context
	var idleCancel context.CancelFunc
	defer func() {
		if idleCancel != nil {
			idleCancel()
		}
	}()
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	authorized := func() bool {
		if route.ctx.Err() != nil {
			return false
		}
		a.rosterMu.RLock()
		peers, at := a.pathRoster, a.pathRosterAt
		a.rosterMu.RUnlock()
		if time.Since(at) > 45*time.Second {
			return false
		}
		current, err := a.targetFromRoster(id, peers)
		return err == nil && current == b
	}
	path := func() (bool, bool) {
		selected, ok := observedPeerPath(a.engine, b)
		return selected.direct, ok
	}
	recentVideo := func() bool {
		last := route.lastVideo.Load()
		return last > 0 && time.Since(desktopStreamClock)-time.Duration(last) < 450*time.Millisecond
	}
	for {
		select {
		case <-route.ctx.Done():
			return
		case <-tick.C:
		}
		last := route.lastVideo.Load()
		if last == 0 || time.Since(desktopStreamClock)-time.Duration(last) > 15*time.Second || !authorized() {
			current.Store(nil)
			readings.player.Store(nil)
			if idleCancel != nil {
				idleCancel()
				idleCancel = nil
			}
			continue
		}
		if review.result != nil {
			video := recentVideo()
			if !video {
				current.Store(nil)
				readings.player.Store(nil)
			}
			request, outcome, done := review.poll(video)
			if !done {
				continue
			}
			if session != nil && session.Err() == nil && authorized() {
				health.reviewed(time.Now(), request, outcome)
			}
		}
		if idleCancel == nil {
			session, idleCancel = context.WithCancel(route.ctx)
			recovery = &desktopRouteRecovery{}
			health = liveRouteHealth{}
		}
		changed, switching := recovery.observe(session, a.engine, b, path, recentVideo, authorized, func() bool { return false })
		if changed != "" {
			health.recoveredFromOutage(time.Now(), changed)
		}
		if switching || time.Since(desktopStreamClock)-time.Duration(last) > 3*time.Second {
			current.Store(nil)
			readings.player.Store(nil)
			continue
		}
		before, verified := observedPeerPath(a.engine, b)
		ctx, stop := context.WithTimeout(route.ctx, 650*time.Millisecond)
		rtt := peerRTT(ctx, a.engine, b.ip)
		stop()
		after, ok := observedPeerPath(a.engine, b)
		healthRTT := -1
		if !verified || !ok || before != after || !authorized() {
			current.Store(nil)
		} else {
			now := time.Now()
			health.observePath(now, after.direct)
			reading := readings.recordPath(after, b, rtt, now)
			if ms := readings.pathRTT(reading, now); ms > 0 {
				healthRTT = ms
			}
		}
		req, needed := health.observe(time.Now(), healthRTT)
		if !needed {
			continue
		}
		if req.explore && !req.compareDirect && verified && ok && before == after && after.direct {
			health.reviewed(time.Now(), req, "healthy")
			continue
		}
		review.start(session, req, func(ctx context.Context, dialTimeout time.Duration) string {
			return reviewLiveRoute(ctx, req, func() routeReading {
				initial, ok := observedPeerPath(a.engine, b)
				reading := routeReading{known: ok, routeQuality: routeQuality{direct: initial.direct}}
				if !ok {
					return reading
				}
				for range routeSamples {
					sample, cancel := context.WithTimeout(ctx, 550*time.Millisecond)
					ms := peerRTT(sample, a.engine, b.ip)
					cancel()
					if ms > 0 {
						reading.samples = append(reading.samples, ms)
					}
					if ctx.Err() != nil {
						break
					}
				}
				now, ok := observedPeerPath(a.engine, b)
				if now != initial || !ok {
					reading.known = false
					reading.samples = nil
				}
				return reading
			}, func(direct bool) ([]int, bool) {
				return measureStandbyPath(ctx, a.engine, b, direct, 550*time.Millisecond, dialTimeout, authorized)
			}, func(direct bool) (func(bool) bool, bool) {
				current.Store(nil)
				readings.player.Store(nil)
				return beginPairedPathTrial(ctx, a.engine, b, direct, dialTimeout)
			}, authorized)
		})
	}
}
