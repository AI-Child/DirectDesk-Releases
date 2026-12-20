package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/netbirdio/netbird/client/embed"
	"github.com/netbirdio/netbird/client/internal/peer"
	log "github.com/sirupsen/logrus"
)

type command struct {
	Op, ID             string
	TransferID, Path   string
	Username, Password string
	Enabled            *bool
	Remember           *bool
	RTT                *int
	ActiveTimeout      bool
}
type response struct {
	SelfID        string    `json:"selfId,omitempty"`
	Kind          string    `json:"kind"`
	ID            string    `json:"id,omitempty"`
	PhoneViewID   string    `json:"phoneViewId,omitempty"`
	FrameWidth    int       `json:"frameWidth,omitempty"`
	FrameHeight   int       `json:"frameHeight,omitempty"`
	Code          string    `json:"code,omitempty"`
	Reason        string    `json:"reason,omitempty"`
	AuthMode      string    `json:"authMode,omitempty"`
	HasSavedLogin *bool     `json:"hasSavedLogin,omitempty"`
	URL           string    `json:"url,omitempty"`
	Message       string    `json:"message,omitempty"`
	Modules       string    `json:"modules,omitempty"`
	Address       string    `json:"address,omitempty"`
	Route         string    `json:"route,omitempty"`
	RouteRTT      int       `json:"routeRttMs,omitempty"`
	Devices       *[]device `json:"devices,omitempty"`
	AccountTag    string    `json:"accountTag,omitempty"`
	Enabled       *bool     `json:"enabled,omitempty"`
	Persistence   string    `json:"persistence,omitempty"`
	TransferID    string    `json:"transferId,omitempty"`
	FileName      string    `json:"fileName,omitempty"`
	FileSize      int64     `json:"fileSize,omitempty"`
	Transferred   int64     `json:"transferred,omitempty"`
}

type link struct {
	personal        *personalMesh
	files           fileTransfers
	ctx             context.Context
	native          *nativeDeployment
	configError     error
	emit            func(response)
	token           sessionToken
	pendingRenewal  *sessionToken
	sessionOnly     bool
	nativeChecked   time.Time
	client          *embed.Client
	deviceRenewal   deviceSessionRenewal
	egress          string
	configuredRelay string
	relayPreference string
	lastRelayTrial  relayTrial
	host            *streamForwarder
	viewers         map[string]controllerSession
	phoneView       *phoneViewSession
	self            netip.Addr
	mu              sync.RWMutex
	bindings        map[string]binding
	validUntil      time.Time
	directoryGrace  *directoryGrace
	aliasHistory    map[netip.Addr]string
}

type controllerSession struct {
	forwarder    *streamForwarder
	peer         binding
	address      netip.Addr
	health       *liveRouteHealth
	adapters     *adapterRecovery
	pathRecovery *desktopRouteRecovery
	route        *streamRouteStatus
	routeReview  *streamRouteReview
}

func accountTag(owner string) string {
	return scopedAccountTag(cloud, owner)
}

func scopedAccountTag(scope, owner string) string {
	sum := sha256.Sum256([]byte(scope + "\x00" + owner))
	return hex.EncodeToString(sum[:])
}

func (l *link) management() string {
	if l.native != nil {
		return l.native.ManagementURL
	}
	return cloud
}

func (l *link) deploymentKey() string {
	if l.native != nil {
		return l.native.key()
	}
	return ""
}

func (l *link) accountScope(owner string) string {
	if l.native != nil {
		return scopedAccountTag(l.native.key(), owner)
	}
	return accountTag(owner)
}

func (l *link) mode() string {
	if l.native != nil {
		return "native"
	}
	return ""
}

func (l *link) accountState(r response) response {
	r.AuthMode = l.mode()
	if l.native != nil {
		path, err := deploymentTokenPath(l.deploymentKey())
		var saved bool
		if err == nil {
			info, e := os.Stat(path)
			saved = e == nil && info.Mode().IsRegular()
		}
		r.HasSavedLogin = &saved
	}
	return r
}

func (l *link) checkedSession(t sessionToken, refresh *cloudRefresh, rejectedAccess bool) (sessionToken, error) {
	if t.NativeDeployment != l.deploymentKey() {
		return t, errReauthRequired
	}
	var next sessionToken
	var err error
	if l.native != nil {
		next, err = l.native.renew(l.ctx, t)
	} else {
		if !rejectedAccess && reusableCloudAccess(t) {
			err = verifyRenewedAt(l.ctx, l.management(), t, t, !l.sessionOnly)
			if !errors.Is(err, errDirectoryUnauthorized) {
				return t, err
			}
		}
		next, err = refresh.exchange(l.ctx, t)
	}
	if err == nil {
		err = verifyRenewedAt(l.ctx, l.management(), t, next, !l.sessionOnly)
	}
	return next, err
}

func matchingManagement(actual *url.URL, approved string) bool {
	want, err := url.Parse(approved)
	if err != nil || actual == nil || actual.Scheme != "https" || want.Scheme != "https" ||
		actual.Opaque != "" || actual.User != nil || actual.RawQuery != "" || actual.ForceQuery || actual.Fragment != "" ||
		(actual.EscapedPath() != "" && actual.EscapedPath() != "/") {
		return false
	}
	port := func(u *url.URL) string {
		if u.Port() == "" {
			return "443"
		}
		return u.Port()
	}
	return strings.EqualFold(actual.Hostname(), want.Hostname()) && port(actual) == port(want)
}

var (
	errLocalRegistration        = errors.New("账号服务未确认本机设备归属。")
	errLocalRegistrationPending = fmt.Errorf("%w 正在等待本机设备进入账号目录。", errTemporarilyUnavailable)
)

func accountError(err error) response {
	r := response{Kind: "error", Message: err.Error()}
	switch {
	case errors.Is(err, errInvalidCredentials):
		r.Code, r.Message = "invalid_credentials", errInvalidCredentials.Error()
	case errors.Is(err, errReauthRequired):
		r.Code, r.Message = "reauth_required", errReauthRequired.Error()
		if errors.Is(err, errNoRefreshGrant) {
			r.Reason = "no_refresh_grant"
		} else if errors.Is(err, errDeviceReauthRequired) {
			r.Reason = "device_session_rejected"
		}
	case errors.Is(err, errTemporarilyUnavailable), directoryRejected(err):
		r.Code, r.Message = "temporarily_unavailable", errTemporarilyUnavailable.Error()
	}
	return r
}

func (l *link) reportError(err error) {
	if errors.Is(err, errDirectoryDeferred) {
		l.emit(response{Kind: "directoryDelayed"})
		return
	}
	r := accountError(err)
	r = l.accountState(r)
	// A later resume reads the latest protected credential and checks the
	// owner afresh. Never retry a potentially rotated credential on this link.
	if r.Code != "" {
		l.close()
	}
	l.emit(r)
}

func verifyRenewedSession(ctx context.Context, previous, next sessionToken, persist bool) error {
	return verifyRenewedAt(ctx, cloud, previous, next, persist)
}

func verifyRenewedAt(ctx context.Context, management string, previous, next sessionToken, persist bool) error {
	if previous.NativeDeployment != next.NativeDeployment || previous.NativeSubject != next.NativeSubject || previous.NativeSessionID != next.NativeSessionID ||
		(next.NativeDeployment != "" && next.NativeSubject != next.Owner) ||
		previous.Owner == "" || next.Owner != previous.Owner {
		return errors.New("无法重新确认设备归属。")
	}
	owner, err := currentOwnerAt(ctx, management, next.Access)
	if err != nil && !errors.Is(err, errTemporarilyUnavailable) && !directoryRejected(err) {
		return err
	}
	if err == nil && owner != previous.Owner {
		return errors.New("无法重新确认设备归属。")
	}
	// A refresh can rotate the credential before the directory becomes reachable.
	// Keep the new value bound to the expected owner. A later resume must verify
	// that owner again before starting the network or exposing any peer.
	if persist && next != previous {
		if saveErr := saveSession(next); saveErr != nil {
			return errors.New("Windows 无法保存续期后的会话。")
		}
	}
	return err
}

func appHostname() string {
	s, _ := os.Hostname()
	s = strings.ToLower(s)
	s = strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' {
			return r
		}
		return '-'
	}, s)
	s = strings.Trim(s, "-")
	if s == "" {
		s = "windows"
	}
	if len(s) > 48 {
		s = s[:48]
	}
	return devicePrefix + s
}

func (l *link) join(c command, refresh *cloudRefresh) error {
	if l.client != nil {
		return l.refresh(true)
	}
	var t sessionToken
	var err error
	if c.Op == "resume" {
		t, err = readSessionFor(l.deploymentKey())
		if os.IsNotExist(err) {
			l.emit(l.accountState(response{Kind: "signedOut"}))
			return nil
		}
		if err != nil {
			return errors.New("Windows 无法读取已保存的会话，请点击登录账号。")
		}
		t, err = l.checkedSession(t, refresh, false)
		if err != nil {
			return err
		}
	} else {
		if l.native != nil {
			t, err = l.native.login(l.ctx, c.Username, c.Password)
		} else if c.Op == "loginQr" {
			t, err = scanLogin(l.ctx, !l.sessionOnly, l.emit)
		} else {
			t, err = interactive(l.ctx, !l.sessionOnly, func(s string) { l.emit(response{Kind: "auth", URL: s}) })
		}
		c.Password = ""
		if err != nil {
			// The interactive boundary returns only fixed user-facing text.
			return err
		}
		t.Owner, err = currentOwnerAt(l.ctx, l.management(), t.Access)
		if err == nil && l.native != nil && (t.NativeSubject == "" || t.Owner != t.NativeSubject) {
			err = errors.New("账号服务未确认当前用户，无法加载设备。")
		}
		if err != nil {
			l.revoke(t)
			return err
		}
		if !l.sessionOnly {
			if err = saveSession(t); err != nil {
				l.revoke(t)
				return errors.New("Windows 无法保存受保护的登录会话。")
			}
			// The later network startup can fail even though this exact account
			// can now resume. No devices are authorized by this receipt.
			l.emit(response{Kind: "loginSaved", AccountTag: l.accountScope(t.Owner)})
		}
	}
	// A different account receives a separate device identity and pairing history.
	l.token = t
	l.nativeChecked = time.Now()
	l.aliasHistory = make(map[netip.Addr]string)
	// A new login always begins with the system route. Alternative network
	// adapters are evaluated only when the user connects to an owned device.
	l.egress = ""
	l.lastRelayTrial = relayTrial{}
	if err = l.setRelayPreference(""); err != nil {
		return err
	}
	if err = os.Unsetenv("DIRECTDESK_SESSION_EGRESS4"); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(l.ctx, 45*time.Second)
	defer cancel()
	if err = l.startNetwork(ctx); err != nil {
		return err
	}
	if err = l.firstDirectory(refresh, true); err != nil {
		l.close()
	}
	return err
}

func (l *link) startNetwork(ctx context.Context) error {
	base, err := deploymentTokenPath(l.deploymentKey())
	if err != nil {
		return err
	}
	folder := filepath.Join(filepath.Dir(base), l.accountScope(l.token.Owner))
	if err = os.MkdirAll(folder, 0700); err != nil {
		return errors.New("无法保存本机设备身份。")
	}
	port := 0
	eager := false
	client, err := embed.New(embed.Options{DeviceName: appHostname(), JWTToken: l.token.registrationToken(), ManagementURL: l.management(), ConfigPath: filepath.Join(folder, "engine.json"), DisableClientRoutes: true, BlockLANAccess: true, WireguardPort: &port, LazyConnectionEnabled: &eager, LogOutput: io.Discard, LogLevel: "error"})
	if err != nil {
		return errors.New("内置网络组件未能初始化。")
	}
	cfg, err := client.GetConfig()
	if err != nil || !matchingManagement(cfg.ManagementURL, l.management()) {
		return errors.New("当前受管网络配置与此账号入口不一致。")
	}
	if err = client.Start(ctx); err != nil {
		if ctx.Err() != nil || isTemporaryNetworkError(err) {
			return errTemporarilyUnavailable
		}
		return errors.New("内置网络尚未连上。请检查网络和设备注册权限。")
	}
	l.client = client
	return nil
}

func (l *link) firstDirectory(refresh *cloudRefresh, publish bool) error {
	return waitForLocalRegistration(l.ctx, func() error { return l.refreshDirectory(refresh, publish) })
}

func waitForLocalRegistration(ctx context.Context, read func() error) error {
	// Cloud registration and the first directory snapshot can finish slightly apart.
	for attempt := 0; ; attempt++ {
		err := read()
		if !errors.Is(err, errLocalRegistrationPending) || attempt == 3 {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func (l *link) refresh(publish bool) error {
	return l.refreshDirectory(&cloudRefresh{getProvider: provider}, publish)
}

type directoryRenewalMode uint8

const (
	directoryRenewalNormal directoryRenewalMode = iota
	directoryRenewalRejected
	directoryRenewalDevice
)

// Only replace the live grant after its owner is confirmed. If rotation
// succeeded but the owner API was unavailable, retry that read with the
// returned grant. If its access expires, renew from the latest refresh token.
func (l *link) advanceDirectorySession(refresh *cloudRefresh, mode directoryRenewalMode) error {
	previous := l.token
	var next sessionToken
	var err error
	if l.pendingRenewal != nil {
		next = *l.pendingRenewal
		if time.Now().Before(next.Expires) {
			err = verifyRenewedAt(l.ctx, l.management(), previous, next, false)
		} else {
			next, err = l.checkedSession(next, refresh, true)
		}
	} else {
		next, err = l.checkedSession(previous, refresh, mode != directoryRenewalNormal)
	}
	if err == nil {
		l.token = next
		l.pendingRenewal = nil
		l.nativeChecked = time.Now()
		return nil
	}
	if errors.Is(err, errTemporarilyUnavailable) && next != previous && next.Access != "" {
		l.pendingRenewal = &next
	} else {
		l.pendingRenewal = nil
	}
	// A proactive renewal can fail before the issuer returns a new grant.
	// The last verified directory is still usable within its original window.
	// An access token explicitly rejected by the directory never gets grace.
	if mode != directoryRenewalRejected && errors.Is(err, errTemporarilyUnavailable) {
		return errDirectoryReadUnavailable
	}
	return err
}

func (l *link) resumableGrant() sessionToken {
	if l.pendingRenewal != nil {
		return *l.pendingRenewal
	}
	return l.token
}

func (l *link) directoryPeers(refresh *cloudRefresh) ([]directoryPeer, error) {
	var peers []directoryPeer
	err := readAPIAt(l.ctx, l.management(), l.token.Access, "/api/peers", &peers)
	if errors.Is(err, errDirectoryUnauthorized) && l.native == nil && !refresh.attempted {
		if err := l.advanceDirectorySession(refresh, directoryRenewalRejected); err != nil {
			return nil, err
		}
		// This request uses a newly verified grant for the same owner.
		// A read outage can keep the existing streams only within their old deadline.
		err = readAPIAt(l.ctx, l.management(), l.token.Access, "/api/peers", &peers)
	}
	if errors.Is(err, errTemporarilyUnavailable) {
		return nil, errDirectoryReadUnavailable
	}
	return peers, err
}

func (l *link) refreshDirectory(refresh *cloudRefresh, publish bool) (err error) {
	defer func() {
		if err != nil && !errors.Is(err, errDirectoryDeferred) {
			l.clearBindings()
			l.disconnect()
			if l.native != nil && l.host != nil {
				l.host.Close()
				l.host = nil
			}
		}
	}()
	if l.client == nil {
		return errors.New("请先在 DirectDesk 登录。")
	}
	if l.directoryGrace != nil && !time.Now().Before(l.directoryGrace.deadline) {
		return errTemporarilyUnavailable
	}
	previousToken := l.token
	if l.pendingRenewal != nil || (!refresh.attempted && l.token.renewalDue(time.Now())) ||
		(l.native != nil && time.Since(l.nativeChecked) >= time.Minute) {
		if e := l.advanceDirectorySession(refresh, directoryRenewalNormal); e != nil {
			if errors.Is(e, errDirectoryReadUnavailable) && l.keepVerifiedDirectory() {
				return errDirectoryDeferred
			}
			return e
		}
	}
	peers, e := l.directoryPeers(refresh)
	if e != nil {
		if errors.Is(e, errDirectoryReadUnavailable) && l.keepVerifiedDirectory() {
			return errDirectoryDeferred
		}
		return e
	}
	status, e := l.client.Status()
	if e != nil {
		return errors.New("无法读取内置网络状态。")
	}
	l.self = parseIP(status.LocalPeerState.IP)
	if err := checkLocalRegistration(l.token.Owner, l.self, peers); err != nil {
		return err
	}
	if !l.sessionOnly {
		e := l.deviceRenewal.start(l.ctx, l.client, previousToken, time.Now(), func() (sessionToken, error) {
			if previousToken.registrationToken() == l.token.registrationToken() && !refresh.attempted {
				if err := l.advanceDirectorySession(refresh, directoryRenewalDevice); err != nil {
					return sessionToken{}, err
				}
			}
			return l.token, nil
		})
		if e != nil && !errors.Is(e, errDirectoryReadUnavailable) {
			return e
		}
	}
	type identity struct {
		key, fqdn, route string
		rtt              time.Duration
	}
	identities := make(map[netip.Addr]identity)
	for _, p := range status.Peers {
		ip := parseIP(p.IP)
		if ip.Is4() {
			var route string
			if p.ConnStatus == peer.StatusConnected {
				route = "P2P"
				if p.Relayed {
					route = "Relayed"
				}
			}
			identities[ip] = identity{p.PubKey, p.FQDN, route, p.Latency}
		}
	}
	devices, bindings := ownedDevices(l.token.Owner, l.self, peers, func(ip netip.Addr) (string, string) { p := identities[ip]; return p.key, p.fqdn })
	bindAliases(devices, bindings, l.aliasHistory)
	for i := range devices {
		if b, ok := bindings[devices[i].ID]; ok {
			state := identities[b.ip]
			devices[i].Route = state.route
			if state.route == "P2P" && state.rtt > 0 {
				devices[i].LatencyMS = max(1, int(state.rtt.Milliseconds()))
			}
		}
	}
	writeTrialRouteReport(status, bindings)
	l.mu.Lock()
	l.bindings = bindings
	l.validUntil = time.Now().Add(45 * time.Second)
	if l.token.Expires.Before(l.validUntil) {
		l.validUntil = l.token.Expires
	}
	l.mu.Unlock()
	if session := l.activePhoneView(); session != nil && bindings[session.id] != session.peer {
		l.closePhoneView(session.id)
	}
	for id, session := range l.viewers {
		if bindings[id] != session.peer {
			l.disconnectPeer(id)
			l.emit(response{Kind: "disconnected", ID: id})
		}
	}
	if !l.endDirectoryGrace(true) {
		return errTemporarilyUnavailable
	}
	// Connect and share need a fresh owner-verified binding. The periodic device
	// list measures any missing RTT; those optional dials should not hold up a stream.
	if publish {
		l.refreshPersonal(bindings, l.validUntil)
		measureMissingRTT(l.ctx, l.client, devices, bindings)
		var selfID string
		for _, p := range peers {
			if p.Owner == l.token.Owner && parseIP(p.IP) == l.self {
				selfID = p.ID
				break
			}
		}
		l.emit(response{Kind: "devices", SelfID: selfID, Devices: &devices, AccountTag: l.accountScope(l.token.Owner), Persistence: l.loginPersistence()})
	}
	return nil
}

func (l *link) loginPersistence() string {
	if l.sessionOnly {
		return "temporary"
	}
	if l.native != nil {
		if l.native.publishableKey != "" {
			return "device_refresh"
		}
		return "native_session"
	}
	if l.token.Refresh == "" {
		return "limited"
	}
	return "trusted"
}

func (l *link) setAutoLogin(enabled bool) {
	// Keep the live network and viewer intact. Only change whether a future
	// process may recover this account from the current Windows user profile.
	var err error
	resumable := l.resumableGrant()
	if !enabled {
		l.sessionOnly = true
		l.deviceRenewal.stop()
		err = forgetSessionFor(l.deploymentKey())
	} else if l.client == nil || resumable.Owner == "" || resumable.NativeDeployment != l.deploymentKey() || !resumable.Expires.After(time.Now()) {
		err = errors.New("当前登录不能保存，请重新验证账号。")
	} else {
		err = saveSession(resumable)
		if err == nil {
			l.sessionOnly = false
		}
	}
	if err != nil {
		// A settings failure must not take down the current remote session.
		l.emit(l.accountState(response{Kind: "error", Code: "persistence_failed", Message: "无法更新本机自动登录设置。"}))
		return
	}
	l.emit(l.accountState(response{Kind: "autoLogin", Enabled: &enabled, Persistence: l.loginPersistence()}))
}

func (l *link) sourceFor(ip netip.Addr) (netip.Addr, bool) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	if !time.Now().Before(l.validUntil) {
		return netip.Addr{}, false
	}
	for _, b := range l.bindings {
		if b.ip == ip {
			key, _, ok := l.client.IdentityForIP(ip)
			if ok && key != "" && key == b.key && b.alias.IsValid() {
				return b.alias, true
			}
			break
		}
	}
	return netip.Addr{}, false
}
func (l *link) clearBindings() {
	l.closePhoneView("")
	l.endDirectoryGrace(false)
	l.stopPersonal()
	l.mu.Lock()
	l.bindings = nil
	l.validUntil = time.Time{}
	l.mu.Unlock()
}
func (l *link) disconnect() {
	l.closePhoneView("")
	for id := range l.viewers {
		l.disconnectPeer(id)
	}
}

func (l *link) disconnectPeer(id string) {
	l.closePhoneView(id)
	if session, ok := l.viewers[id]; ok {
		session.forwarder.Close()
		delete(l.viewers, id)
	}
}
func (l *link) revoke(t sessionToken) error {
	if l.native == nil || t.NativeSession == "" || t.NativeDeployment != l.deploymentKey() {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return l.native.revoke(ctx, t)
}

func (l *link) logout() {
	l.stopPersonal()
	// A saved session may exist even when the network never started.
	t := l.resumableGrant()
	if t.NativeSession == "" && l.native != nil {
		t, _ = readSessionFor(l.deploymentKey())
	}
	if err := forgetSessionFor(l.deploymentKey()); err != nil {
		l.emit(l.accountState(response{Kind: "error", Message: err.Error()}))
		return
	}
	err := l.revoke(t)
	l.token = sessionToken{}
	l.pendingRenewal = nil
	if err != nil {
		l.emit(l.accountState(response{Kind: "signedOut", Message: "已退出本机，账号服务器暂未确认注销。"}))
		return
	}
	l.emit(l.accountState(response{Kind: "signedOut"}))
}

func (l *link) close() {
	l.deviceRenewal.stop()
	phone := l.activePhoneView()
	l.clearBindings()
	l.disconnect()
	if phone != nil {
		select {
		case <-phone.finished:
		case <-time.After(1500 * time.Millisecond):
		}
	}
	if l.host != nil {
		l.host.Close()
		l.host = nil
	}
	if l.client != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
		_ = l.client.Stop(ctx)
		cancel()
		l.client = nil
	}
	if l.sessionOnly {
		l.revoke(l.resumableGrant())
	}
	l.token = sessionToken{}
	l.pendingRenewal = nil
}

func (l *link) handle(c command) error {
	if l.configError != nil {
		return l.configError
	}
	switch c.Op {
	case "viewPhone":
		if err := l.openPhoneView(c.ID); err != nil {
			l.emit(response{Kind: "phoneViewFailed", ID: c.ID, Message: err.Error()})
		}
		return nil
	case "closePhoneView":
		l.closePhoneView(c.ID)
		return nil
	case "sendFile", "sendHostedFile":
		if l.directoryGrace != nil {
			l.emit(response{Kind: "fileResult", ID: c.ID, Message: "账号设备目录暂时无法读取，请稍后再发送文件。"})
			return nil
		}
		if c.Op == "sendHostedFile" {
			l.queueHostedFile(c)
		} else {
			l.sendSelectedFile(c)
		}
		return nil
	case "saveFile", "cancelFile":
		l.files.decide(c.TransferID, c.Path, c.Op == "cancelFile")
		return nil
	case "streamHealth":
		if c.RTT != nil {
			l.observeStreamHealth(c.ID, *c.RTT)
		}
		return nil
	case "setAutoLogin":
		if c.Enabled == nil {
			l.emit(l.accountState(response{Kind: "error", Code: "persistence_failed", Message: "未指定自动登录设置。"}))
			return nil
		}
		l.setAutoLogin(*c.Enabled)
		return nil
	case "login", "loginQr", "resume", "nativeLogin":
		if c.Op == "nativeLogin" && l.native == nil {
			return errors.New("本机未配置客户端账号登录。")
		}
		if (c.Op == "login" || c.Op == "loginQr") && l.native != nil {
			l.emit(l.accountState(response{Kind: "signedOut"}))
			return nil
		}
		if c.Op != "nativeLogin" && (c.Password != "" || c.Username != "") {
			return errors.New("无法识别账号登录请求。")
		}
		if l.client == nil {
			if c.Op != "resume" && l.token.NativeSession != "" && l.sessionOnly {
				l.revoke(l.token)
				l.token = sessionToken{}
			}
			l.sessionOnly = c.Op != "resume" && ((c.Remember != nil && !*c.Remember) || (l.native != nil && c.Remember == nil))
			if l.sessionOnly {
				if err := forgetSessionFor(l.deploymentKey()); err != nil {
					return err
				}
			}
		}
		return l.join(c, &cloudRefresh{getProvider: provider})
	case "devices":
		return l.refresh(true)
	case "disconnect":
		if c.ID == "" {
			l.disconnect()
		} else {
			l.disconnectPeer(c.ID)
		}
		return nil
	case "share":
		enabled := c.Enabled != nil && *c.Enabled
		if !enabled {
			if l.host != nil {
				l.host.Close()
				l.host = nil
			}
			l.emit(response{Kind: "shared", Enabled: &enabled})
			return nil
		}
		if l.client == nil {
			return errors.New("请在开启账号共享前登录。")
		}
		if l.host != nil {
			l.emit(response{Kind: "shared", Enabled: &enabled})
			return nil
		}
		if err := l.refresh(false); err != nil {
			return err
		}
		if l.openReceiveBridge(l.client) {
			l.emit(response{Kind: "shared", Enabled: &enabled})
		}
		return nil
	case "connect", "recover":
		recovering := c.Op == "recover"
		previous, hadViewer := l.viewers[c.ID]
		ready, failed := "ready", "connectError"
		if !recovering {
			l.emit(response{Kind: "connectProgress", Code: "directory", ID: c.ID})
		}
		if recovering {
			ready, failed = "recovered", "recoveryError"
			if !hadViewer {
				l.emit(response{Kind: failed, ID: c.ID})
				return nil
			}
		}
		if err := l.refresh(false); err != nil {
			if errors.Is(err, errDirectoryDeferred) {
				if recovering {
					l.disconnectPeer(c.ID)
				}
				l.emit(response{Kind: failed, ID: c.ID, Code: "directoryDelayed"})
				return nil
			}
			return err
		}
		if recovering {
			// A just-failed player can only resume its existing authorized peer.
			// A different key or an already disconnected bridge requires a new activation.
			current, exists := l.viewers[c.ID]
			if !exists || current.forwarder != previous.forwarder || current.peer != previous.peer {
				l.emit(response{Kind: failed, ID: c.ID})
				return nil
			}
			l.disconnectPeer(c.ID)
		}
		if session, exists := l.viewers[c.ID]; exists {
			path, known := l.currentPeerPath(session.peer)
			session.identifyRoute(path, known, time.Now())
			l.emit(response{Kind: ready, ID: c.ID, Address: session.address.String(), Route: session.route.label()})
			return nil
		}
		b, ok := l.bindings[c.ID]
		if _, valid := l.sourceFor(b.ip); !ok || !valid {
			l.emit(response{Kind: failed, ID: c.ID, Message: "设备已离线或无法确认归属。"})
			return nil
		}
		var startup desktopProbe
		if len(l.viewers) == 0 {
			expectedKey := b.key
			var backup *adapterRecovery
			if recovering && previous.peer == b {
				backup = previous.adapters
			}
			if !recovering {
				l.emit(response{Kind: "connectProgress", Code: "desktop", ID: c.ID})
				startup = probeDesktopRoute(l.ctx, l.client, b, l.currentPeerPath)
			} else if c.ActiveTimeout && previous.peer == b {
				startup = probeRestoredDirectDesktop(l.ctx, l.client, b, l.currentPeerPath)
			}
			var routeErr error
			if startup.status != "ready" {
				if !recovering {
					l.emit(response{Kind: "connectProgress", Code: startup.status, ID: c.ID})
				}
				routeErr = l.chooseRouteWithStandby(c.ID, expectedKey, recovering, backup)
			}
			if err := routeErr; err != nil {
				if errors.Is(err, errRouteUnavailable) {
					l.emit(response{Kind: failed, ID: c.ID, Code: "noRoute", Message: "未能建立到所选设备的线路。"})
					return nil
				}
				return err
			}
			b = l.bindings[c.ID]
			if _, valid := l.sourceFor(b.ip); b.key != expectedKey || !valid {
				l.emit(response{Kind: failed, ID: c.ID, Message: "选中的设备已下线。"})
				return nil
			}
		}
		path, known := l.currentPeerPath(b)
		if startup.status != "ready" || !known || path != startup.path {
			if !recovering {
				l.emit(response{Kind: "connectProgress", Code: "desktopReadiness", ID: c.ID})
			}
			selected := l.client
			bound := func() bool {
				alias, valid := l.sourceFor(b.ip)
				return l.ctx.Err() == nil && selected != nil && valid && alias == b.alias && l.bindings[c.ID] == b
			}
			service := netip.AddrPortFrom(b.ip, streamTCP[1])
			if err := waitDesktopService(l.ctx, selected, service, bound); err != nil {
				code, message := "desktopService", "对方的桌面服务未及时返回有效响应，请稍后重试。"
				if errors.Is(err, errDesktopPeerChanged) {
					code, message = "deviceChanged", "设备已下线或身份发生变化，请刷新后重试。"
				}
				l.emit(response{Kind: failed, ID: c.ID, Code: code, Message: message})
				return nil
			}
		}
		address := netip.MustParseAddr(streamLoop)
		for _, session := range l.viewers {
			if session.address == address {
				address = controllerAddress(b.alias)
				break
			}
		}
		viewer, err := startStreamControllerAt(l.ctx, l.client, b.ip, address)
		if err != nil {
			l.emit(response{Kind: failed, ID: c.ID, Code: "localPort", Message: "无法为这台设备打开本机串流端口。"})
			return nil
		}
		if l.viewers == nil {
			l.viewers = make(map[string]controllerSession)
		}
		path, known = l.currentPeerPath(b)
		health := &liveRouteHealth{}
		if known {
			health.observePath(time.Now(), path.direct)
		}
		session := controllerSession{forwarder: viewer, peer: b, address: address, health: health, adapters: &adapterRecovery{}, pathRecovery: &desktopRouteRecovery{}, route: &streamRouteStatus{path: path, known: known}, routeReview: &streamRouteReview{}}
		l.viewers[c.ID] = session
		l.emit(response{Kind: ready, ID: c.ID, Address: address.String(), Route: session.route.label()})
		go l.watchViewerFiles(l.client, session, c.ID)
		return nil
	default:
		return errors.New("无法识别设备操作。")
	}
}

func main() {
	log.SetOutput(io.Discard)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if len(os.Args) > 1 {
		if os.Args[1] == "--check-bundled-identity" {
			bundled, err := compiledNativeDeployment()
			if len(os.Args) == 2 && err == nil && bundled == nil {
				fmt.Println("cloud")
				return
			}
			if (len(os.Args) == 4 || len(os.Args) == 5) && err == nil && bundled != nil {
				publishableKey := ""
				if len(os.Args) == 5 {
					publishableKey = os.Args[4]
				}
				expected, e := configuredNativeDeployment(os.Args[2], os.Args[3], publishableKey)
				if e == nil && expected.key() == bundled.key() && expected.publishableKey == bundled.publishableKey {
					fmt.Println("native")
					return
				}
			}
			os.Exit(2)
		}
		if len(os.Args) == 2 && os.Args[1] == "--check-provider" {
			check, done := context.WithTimeout(ctx, 18*time.Second)
			defer done()
			cfg, err := provider(check)
			if err != nil {
				fmt.Println("provider unavailable")
				os.Exit(1)
			}
			u, _ := url.Parse(cfg.AuthorizationEndpoint)
			fmt.Printf("provider verified: %s; loopback redirect count: %d\n", u.Hostname(), len(cfg.RedirectURLs))
			fmt.Printf("desktop profile includes offline_access: %t\n", slices.Contains(nativeOAuthConfig(cfg).Scopes, "offline_access"))
			return
		}
		os.Exit(2)
	}
	native, configErr := readNativeDeployment()
	runLink(ctx, cancel, os.Stdin, os.Stdout, native, configErr)
}

func runLink(ctx context.Context, cancel context.CancelFunc, reader io.Reader, writer io.Writer, native *nativeDeployment, configErr error) {
	out := json.NewEncoder(writer)
	var outputMu sync.Mutex
	l := link{ctx: ctx, native: native, configError: configErr, configuredRelay: os.Getenv(relayTransportEnv), emit: func(r response) {
		outputMu.Lock()
		defer outputMu.Unlock()
		_ = out.Encode(r)
	}}
	defer l.close()
	input := make(chan command, 1)
	var logout atomic.Bool
	go func() {
		defer cancel()
		scan := bufio.NewScanner(reader)
		scan.Buffer(make([]byte, 2048), 8192)
		for scan.Scan() {
			var c command
			err := json.Unmarshal(scan.Bytes(), &c)
			clear(scan.Bytes())
			if err != nil {
				return
			}
			if c.Op == "stop" || c.Op == "logout" {
				logout.Store(c.Op == "logout")
				return
			}
			select {
			case input <- c:
			case <-ctx.Done():
				return
			}
		}
	}()
	const directoryInterval = 15 * time.Second
	lastCheck := time.Now()
	armed := lastCheck.Add(directoryInterval)
	timer := time.NewTimer(time.Until(armed))
	defer timer.Stop()
	for ctx.Err() == nil {
		next := lastCheck.Add(directoryInterval)
		if l.client != nil {
			next = l.token.nextDirectoryCheck(lastCheck, next)
		}
		if l.directoryGrace != nil {
			retry := lastCheck.Add(3 * time.Second)
			if l.directoryGrace.deadline.Before(retry) {
				retry = l.directoryGrace.deadline
			}
			if retry.Before(next) {
				next = retry
			}
		}
		if !next.Equal(armed) {
			timer.Reset(time.Until(next))
			armed = next
		}
		select {
		case <-ctx.Done():
		case c := <-input:
			if err := l.handle(c); err != nil && ctx.Err() == nil {
				l.reportError(err)
			}
		case result := <-l.deviceRenewal.result:
			if err := l.deviceRenewal.complete(result); err != nil && ctx.Err() == nil {
				l.reportError(err)
			}
		case <-timer.C:
			lastCheck = time.Now()
			if l.client != nil {
				if err := l.refresh(true); err != nil && ctx.Err() == nil {
					l.reportError(err)
				}
			}
		}
	}
	if logout.Load() && configErr == nil {
		l.logout()
	}
}
