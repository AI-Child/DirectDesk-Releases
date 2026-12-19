package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/netbirdio/netbird/client/internal/auth"
	"github.com/netbirdio/netbird/client/internal/profilemanager"
	mgmt "github.com/netbirdio/netbird/shared/management/client"
	"github.com/netbirdio/netbird/shared/management/client/common"
	"golang.org/x/oauth2"
	"golang.org/x/sys/windows"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type sessionToken struct {
	Access, ID, Refresh, Owner                                      string
	NativeDeployment, NativeSession, NativeSubject, NativeSessionID string
	Expires, ReceivedAt                                             time.Time
	UseID                                                           bool
	DeviceGrantClient                                               string
}

const browserLoginWindow = 30 * time.Minute
const tokenExchangeWindow = 20 * time.Second

var (
	errLoginCanceled          = errors.New("登录已取消。")
	errBrowserExpired         = errors.New("浏览器登录等待已超过三十分钟，请重新点击登录。")
	errLoginDeclined          = errors.New("浏览器未授权本次登录，请重新点击登录。")
	errBrowserIdentity        = errors.New("账号服务未能完成浏览器授权，请重新登录。")
	errReauthRequired         = errors.New("账号授权需要本人确认，请重新登录。")
	errNoRefreshGrant         = fmt.Errorf("%w 本次登录没有续期授权。", errReauthRequired)
	errTemporarilyUnavailable = errors.New("账号服务暂时无法连接，请稍后重试。")
	errOAuthProtocol          = errors.New("账号服务返回的授权信息无效。")
	errExchangeTimeout        = &exchangeTimeoutError{}
	errExchange               = errors.New("已收到浏览器授权，但账号服务未能确认登录，请重新登录。")
)

type exchangeTimeoutError struct{}

func (*exchangeTimeoutError) Error() string {
	return "已收到浏览器授权，但联系账号服务超时，请重新登录。"
}
func (*exchangeTimeoutError) Unwrap() error { return errTemporarilyUnavailable }

type browserReply struct {
	code string
	err  error
}

// Fallback scheduling for a provider that omits expires_in. Management must
// independently accept the bearer token before any owner or device is trusted.
func refreshAt(access, id string, useID bool) time.Time {
	if expiry := limitByJWTExpiry(time.Time{}, access, id, useID); !expiry.IsZero() {
		return expiry
	}
	return time.Now().Add(10 * time.Minute)
}

func limitByJWTExpiry(expiry time.Time, access, id string, useID bool) time.Time {
	tokens := []string{access}
	if useID {
		tokens = append(tokens, id)
	}
	for _, token := range tokens {
		fields := strings.Split(token, ".")
		if len(fields) != 3 {
			continue
		}
		data, err := base64.RawURLEncoding.DecodeString(fields[1])
		var times struct {
			Expires int64 `json:"exp"`
		}
		if err != nil || json.Unmarshal(data, &times) != nil || times.Expires <= 0 {
			continue
		}
		t := time.Unix(times.Expires, 0)
		if expiry.IsZero() || t.Before(expiry) {
			expiry = t
		}
	}
	return expiry
}

func (t sessionToken) registrationToken() string {
	if t.UseID {
		return t.ID
	}
	return t.Access
}

func officialLoginURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || (u.Port() != "" && u.Port() != "443") {
		return false
	}
	switch strings.ToLower(u.Hostname()) {
	case "auth.netbird.io", "login.netbird.io", "api.netbird.io":
		return true
	}
	return false
}

// Fetch the OAuth configuration published for the native NetBird client from
// its TLS management endpoint. This operation does not register a peer.
func cloudProviderClient(ctx context.Context) (*mgmt.GrpcClient, error) {
	cfg, err := profilemanager.CreateInMemoryConfig(profilemanager.ConfigInput{ManagementURL: cloud})
	if err != nil {
		return nil, err
	}
	key, err := wgtypes.ParseKey(cfg.PrivateKey)
	if err != nil {
		return nil, err
	}
	return mgmt.NewClient(ctx, cfg.ManagementURL.Host, key, true, cfg.ManagementAuthKeyOption())
}

func provider(ctx context.Context) (*auth.PKCEAuthProviderConfig, error) {
	client, err := cloudProviderClient(ctx)
	if err != nil {
		return nil, err
	}
	defer client.Close()
	flow, err := client.GetPKCEAuthorizationFlow(false)
	if err != nil {
		return nil, err
	}
	p := flow.GetProviderConfig()
	if p == nil || p.GetClientID() == "" || !officialLoginURL(p.GetAuthorizationEndpoint()) || !officialLoginURL(p.GetTokenEndpoint()) {
		return nil, errors.New("unrecognized identity provider")
	}
	var callbacks []string
	for _, s := range p.GetRedirectURLs() {
		u, e := url.Parse(s)
		if e == nil && u.Scheme == "http" && u.User == nil && u.Hostname() == "localhost" && (u.Port() == "53000" || u.Port() == "54000") && (u.Path == "" || u.Path == "/") && u.RawQuery == "" && u.Fragment == "" {
			callbacks = append(callbacks, s)
		}
	}
	if len(callbacks) == 0 {
		return nil, errors.New("no native callback")
	}
	return &auth.PKCEAuthProviderConfig{Audience: p.GetAudience(), ClientID: p.GetClientID(), ClientSecret: p.GetClientSecret(), TokenEndpoint: p.GetTokenEndpoint(), AuthorizationEndpoint: p.GetAuthorizationEndpoint(), Scope: p.GetScope(), RedirectURLs: callbacks, UseIDToken: p.GetUseIDToken(), DisablePromptLogin: p.GetDisablePromptLogin(), LoginFlag: common.LoginFlag(p.GetLoginFlag())}, nil
}

func nativeOAuthConfig(p *auth.PKCEAuthProviderConfig) oauth2.Config {
	// Pin the client authentication style so the library does not resubmit a
	// one-time authorization code or rotating refresh token after an error.
	style := oauth2.AuthStyleInParams
	if p.ClientSecret != "" {
		style = oauth2.AuthStyleInHeader
	}
	return oauth2.Config{ClientID: p.ClientID, ClientSecret: p.ClientSecret, Scopes: strings.Fields(p.Scope), Endpoint: oauth2.Endpoint{AuthURL: p.AuthorizationEndpoint, TokenURL: p.TokenEndpoint, AuthStyle: style}}
}

func loginScopes(scopes []string, remember bool) []string {
	// A profile can omit offline_access even when the issuer offers it. Keep
	// the browser and device grants aligned with the user's auto-login choice.
	requested := slices.DeleteFunc(slices.Clone(scopes), func(scope string) bool {
		return scope == "offline_access"
	})
	if remember {
		requested = append(requested, "offline_access")
	}
	return requested
}

func authorizationURL(cfg *oauth2.Config, p *auth.PKCEAuthProviderConfig, state, verifier string) string {
	params := []oauth2.AuthCodeOption{oauth2.S256ChallengeOption(verifier)}
	var prompt []string
	if p.Audience != "" {
		params = append(params, oauth2.SetAuthURLParam("audience", p.Audience))
	}
	if !p.DisablePromptLogin {
		switch p.LoginFlag {
		case common.LoginFlagPromptLogin:
			prompt = append(prompt, "login")
		case common.LoginFlagMaxAge0:
			params = append(params, oauth2.SetAuthURLParam("max_age", "0"))
		}
	}
	if slices.Contains(cfg.Scopes, "offline_access") {
		prompt = append(prompt, "consent")
	}
	if len(prompt) != 0 {
		params = append(params, oauth2.SetAuthURLParam("prompt", strings.Join(prompt, " ")))
	}
	return cfg.AuthCodeURL(state, params...)
}

func interactive(ctx context.Context, remember bool, notify func(string)) (sessionToken, error) {
	var t sessionToken
	metadata, cancelMetadata := context.WithTimeout(ctx, tokenExchangeWindow)
	p, err := provider(metadata)
	cancelMetadata()
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return t, errLoginCanceled
		}
		return t, safeOAuthError(err)
	}
	cb, listeners, err := listenCallback(p.RedirectURLs)
	if err != nil {
		return t, errors.New("无法打开本机登录回调端口，请关闭其他正在登录的客户端后重试。")
	}
	state, verifier := oauth2.GenerateVerifier(), oauth2.GenerateVerifier()
	cfg := nativeOAuthConfig(p)
	cfg.Scopes = loginScopes(cfg.Scopes, remember)
	cfg.RedirectURL = cb.String()
	code, err := receiveBrowserCode(ctx, cb.Host, state, listeners, func() { notify(authorizationURL(&cfg, p, state, verifier)) })
	if err != nil {
		return t, err
	}
	v, err := exchangeBrowserCode(context.WithValue(ctx, oauth2.HTTPClient, cloudHTTP), &cfg, code, verifier)
	if err != nil {
		return t, err
	}
	return updatedSession(sessionToken{UseID: p.UseIDToken}, v)
}

func receiveBrowserCode(ctx context.Context, host, state string, listeners []net.Listener, notify func()) (string, error) {
	replies := make(chan browserReply, 1)
	server := &http.Server{Handler: callbackHandler(host, state, replies), ReadHeaderTimeout: 3 * time.Second, IdleTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second, MaxHeaderBytes: 8192}
	defer func() {
		_ = server.Close()
		for _, ln := range listeners {
			_ = ln.Close()
		}
	}()
	if ctx.Err() != nil {
		return "", errLoginCanceled
	}
	for _, ln := range listeners {
		go func(l net.Listener) { _ = server.Serve(l) }(ln)
	}
	timer := time.NewTimer(browserLoginWindow)
	defer timer.Stop()
	notify()
	select {
	case <-ctx.Done():
		return "", errLoginCanceled
	case <-timer.C:
		return "", errBrowserExpired
	case reply := <-replies:
		return reply.code, reply.err
	}
}

func exchangeBrowserCode(ctx context.Context, cfg *oauth2.Config, code, verifier string) (*oauth2.Token, error) {
	exchange, stop := context.WithTimeout(ctx, tokenExchangeWindow)
	defer stop()
	v, err := cfg.Exchange(exchange, code, oauth2.VerifierOption(verifier))
	if err != nil {
		switch {
		case errors.Is(ctx.Err(), context.Canceled):
			return nil, errLoginCanceled
		case errors.Is(err, context.DeadlineExceeded) || errors.Is(exchange.Err(), context.DeadlineExceeded):
			return nil, errExchangeTimeout
		default:
			if classified := safeOAuthError(err); classified != errOAuthProtocol {
				return nil, classified
			}
			return nil, errExchange
		}
	}
	return v, nil
}

func listenCallback(registered []string) (*url.URL, []net.Listener, error) {
	for _, s := range registered {
		u, err := url.Parse(s)
		if err != nil || u.Scheme != "http" || u.Hostname() != "localhost" || (u.Port() != "53000" && u.Port() != "54000") {
			continue
		}
		v4, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", u.Port()))
		if err != nil {
			continue
		}
		v6, err := net.Listen("tcp6", net.JoinHostPort("::1", u.Port()))
		if err == nil {
			return u, []net.Listener{v4, v6}, nil
		}
		if errors.Is(err, windows.WSAEAFNOSUPPORT) || errors.Is(err, windows.WSAEADDRNOTAVAIL) {
			return u, []net.Listener{v4}, nil
		}
		_ = v4.Close()
	}
	return nil, nil, errors.New("no free loopback callback")
}

func callbackHandler(host, state string, replies chan<- browserReply) http.Handler {
	var handled atomic.Bool
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		q := r.URL.Query()
		if r.Method != "GET" || !strings.EqualFold(r.Host, host) || r.URL.Path != "/" || len(q["state"]) != 1 || subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(state)) != 1 || len(q["code"]) > 1 || len(q["error"]) > 1 || (q.Has("code") && q.Has("error")) {
			http.Error(w, "请求无效，请回到 DirectDesk。", http.StatusBadRequest)
			return
		}
		if q.Get("code") == "" && q.Get("error") == "" {
			http.Error(w, "缺少授权结果。", http.StatusBadRequest)
			return
		}
		if !handled.CompareAndSwap(false, true) {
			http.Error(w, "请求已处理。", http.StatusConflict)
			return
		}
		reply := browserReply{code: q.Get("code")}
		switch q.Get("error") {
		case "":
		case "access_denied":
			reply.err = errLoginDeclined
		case "temporarily_unavailable", "server_error":
			reply.err = errTemporarilyUnavailable
		default:
			reply.err = errBrowserIdentity
		}
		// This is a receipt for the callback only. The client still needs to
		// exchange the code and confirm the account with the management service.
		const stripCallback = "history.replaceState(null,'','/');"
		const receipt = "<!doctype html><html lang=\"zh-CN\"><meta charset=\"utf-8\"><title>DirectDesk 账号授权</title>" +
			"<script>" + stripCallback + "</script><p>已收到账号授权结果，请返回 DirectDesk。</p></html>"
		scriptHash := sha256.Sum256([]byte(stripCallback))
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; base-uri 'none'; frame-ancestors 'none'; script-src 'sha256-"+
			base64.StdEncoding.EncodeToString(scriptHash[:])+"'")
		w.Header().Set("Content-Length", strconv.Itoa(len(receipt)))
		io.WriteString(w, receipt)
		_ = http.NewResponseController(w).Flush()
		// The first valid callback owns the single buffered slot. Deliver after
		// flushing so closing the listener cannot cut off the browser's receipt.
		replies <- reply
	})
}

func isTemporaryNetworkError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	var cert *tls.CertificateVerificationError
	if errors.As(err, &cert) {
		return false
	}
	var ne net.Error
	var dns *net.DNSError
	// A resolver can return NXDOMAIN for the configured account service while
	// another network can reach it. Resume still requires a fresh owner check.
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()) ||
		(errors.As(err, &dns) && (dns.IsTemporary || dns.IsNotFound)) {
		return true
	}
	var transport *url.Error
	if errors.Is(err, io.ErrUnexpectedEOF) || (errors.As(err, &transport) && errors.Is(err, io.EOF)) {
		return true
	}
	for _, code := range []error{windows.WSAETIMEDOUT, windows.WSAECONNRESET, windows.WSAECONNABORTED, windows.WSAECONNREFUSED, windows.WSAENETDOWN, windows.WSAENETUNREACH, windows.WSAEHOSTUNREACH} {
		if errors.Is(err, code) {
			return true
		}
	}
	s, ok := status.FromError(err)
	if !ok {
		return false
	}
	// gRPC sometimes serializes the TLS error into a status description
	// instead of preserving its Go type. Never return or log that description.
	detail := strings.ToLower(s.Message())
	if strings.Contains(detail, "x509:") || strings.Contains(detail, "certificate") || strings.Contains(detail, "transport: authentication handshake failed") {
		return false
	}
	return s.Code() == codes.Unavailable || s.Code() == codes.DeadlineExceeded
}

func safeOAuthError(err error) error {
	if errors.Is(err, context.Canceled) {
		return errLoginCanceled
	}
	var re *oauth2.RetrieveError
	if errors.As(err, &re) && re.Response != nil {
		code := re.Response.StatusCode
		if code == http.StatusTooManyRequests || code == http.StatusRequestTimeout || (code >= 500 && code <= 599) {
			return errTemporarilyUnavailable
		}
		if code == http.StatusBadRequest || code == http.StatusUnauthorized || code == http.StatusForbidden {
			switch re.ErrorCode {
			case "invalid_grant", "interaction_required", "login_required", "consent_required", "account_selection_required":
				return errReauthRequired
			case "invalid_request":
				// Dex distinguishes an unusable refresh grant from other malformed requests in this field.
				switch re.ErrorDescription {
				case "Refresh token expired.", "Refresh token is invalid or has already been claimed by another client.":
					return errReauthRequired
				}
			case "temporarily_unavailable", "server_error":
				return errTemporarilyUnavailable
			}
		}
	} else if isTemporaryNetworkError(err) {
		return errTemporarilyUnavailable
	}
	return errOAuthProtocol
}

// Credentials can be opaque. Do not accept empty values, controls, spaces
// or non-ASCII in a bearer header or token request.
func validCredential(value string) bool {
	return value != "" && strings.IndexFunc(value, func(r rune) bool { return r < 0x21 || r > 0x7e }) < 0
}

func updatedSession(previous sessionToken, v *oauth2.Token) (sessionToken, error) {
	if v == nil || !strings.EqualFold(v.TokenType, "Bearer") || !validCredential(v.AccessToken) || (v.RefreshToken != "" && !validCredential(v.RefreshToken)) {
		return previous, errOAuthProtocol
	}
	var id string
	if raw := v.Extra("id_token"); raw != nil {
		var ok bool
		if id, ok = raw.(string); !ok || (id != "" && !validCredential(id)) {
			return previous, errOAuthProtocol
		}
	}
	if previous.UseID && id == "" {
		return previous, errOAuthProtocol
	}
	expiry := v.Expiry
	if expiry.IsZero() {
		// x/oauth2 uses a zero time both when expires_in was omitted and
		// when the issuer explicitly supplied zero. Only omission allows a fallback.
		if raw := v.Extra("expires_in"); raw != nil && raw != "" {
			return previous, errOAuthProtocol
		}
		expiry = refreshAt(v.AccessToken, id, previous.UseID)
	} else {
		expiry = limitByJWTExpiry(expiry, v.AccessToken, id, previous.UseID)
	}
	now := time.Now()
	if !expiry.After(now) {
		return previous, errOAuthProtocol
	}
	next := previous
	next.Access, next.ID, next.Expires = v.AccessToken, id, expiry
	next.ReceivedAt = now
	if v.RefreshToken != "" {
		next.Refresh = v.RefreshToken
	}
	return next, nil
}

func (t sessionToken) renewalTime() time.Time {
	// Refresh early only when the issuer gave this session a way to renew.
	// A short-lived cloud login without a grant remains usable until its real expiry.
	if t.Refresh != "" || t.NativeDeployment != "" {
		lead := time.Minute
		// Short-lived grants still get a useful period before the next exchange.
		// Older saved sessions have no receipt time and keep their original schedule.
		if !t.ReceivedAt.IsZero() && t.Expires.After(t.ReceivedAt) {
			lead = min(lead, t.Expires.Sub(t.ReceivedAt)/4)
		}
		return t.Expires.Add(-lead)
	}
	return t.Expires
}

func (t sessionToken) renewalDue(now time.Time) bool {
	return !now.Before(t.renewalTime())
}

func (t sessionToken) nextDirectoryCheck(last, regular time.Time) time.Time {
	// Start the exchange at its scheduled margin, even if a regular poll
	// would occur just before expiry. Never rearm a deadline already handled.
	if t.Refresh != "" || t.NativeDeployment != "" {
		if due := t.renewalTime(); due.After(last) && due.Before(regular) {
			return due
		}
	}
	return regular
}

func reusableCloudAccess(t sessionToken) bool {
	return !t.renewalDue(time.Now()) && validCredential(t.Access) && validCredential(t.registrationToken())
}

// A directory operation may exchange a grant once across its owner and peer lookups.
type cloudRefresh struct {
	getProvider func(context.Context) (*auth.PKCEAuthProviderConfig, error)
	attempted   bool
}

func (r *cloudRefresh) exchange(ctx context.Context, t sessionToken) (sessionToken, error) {
	if r.attempted {
		return t, errReauthRequired
	}
	r.attempted = true
	return exchangeRefresh(context.WithValue(ctx, oauth2.HTTPClient, cloudHTTP), t, r.getProvider)
}

func exchangeRefresh(ctx context.Context, t sessionToken, get func(context.Context) (*auth.PKCEAuthProviderConfig, error)) (sessionToken, error) {
	if ctx.Err() != nil {
		return t, safeOAuthError(ctx.Err())
	}
	if t.Refresh == "" {
		return t, errNoRefreshGrant
	}
	if !validCredential(t.Refresh) {
		return t, errOAuthProtocol
	}
	ctx, cancel := context.WithTimeout(ctx, tokenExchangeWindow)
	defer cancel()
	var cfg oauth2.Config
	if t.DeviceGrantClient != "" {
		p, e := deviceGrantProvider(ctx)
		if e != nil {
			return t, safeOAuthError(e)
		}
		if p.config.ClientID != t.DeviceGrantClient {
			return t, errReauthRequired
		}
		cfg = p.config
	} else {
		p, e := get(ctx)
		if e != nil {
			return t, safeOAuthError(e)
		}
		cfg = nativeOAuthConfig(p)
	}
	v, err := cfg.TokenSource(ctx, &oauth2.Token{RefreshToken: t.Refresh}).Token()
	if err != nil {
		return t, safeOAuthError(err)
	}
	return updatedSession(t, v)
}

func tokenPath() (string, error) { return deploymentTokenPath("") }

func deploymentTokenPath(key string) (string, error) {
	p, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	folder := filepath.Join(p, "DirectDesk", "accounts")
	if key != "" {
		if len(key) != 64 || strings.Trim(key, "0123456789abcdef") != "" {
			return "", errors.New("本机账号配置无效。")
		}
		folder = filepath.Join(folder, "native-"+key)
	}
	return filepath.Join(folder, "session.dpapi"), nil
}

func forgetSession() error { return forgetSessionFor("") }

func forgetSessionFor(key string) error {
	path, err := deploymentTokenPath(key)
	if err == nil {
		err = os.Remove(path)
	}
	if err != nil && !os.IsNotExist(err) {
		return errors.New("无法清除本机登录会话。")
	}
	return nil
}

func protect(data []byte, encrypt bool) ([]byte, error) {
	if len(data) == 0 || len(data) > 128*1024 {
		return nil, errors.New("invalid local session")
	}
	in := windows.DataBlob{Size: uint32(len(data)), Data: &data[0]}
	var out windows.DataBlob
	var err error
	if encrypt {
		err = windows.CryptProtectData(&in, nil, nil, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &out)
	} else {
		err = windows.CryptUnprotectData(&in, nil, nil, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &out)
	}
	if err != nil {
		return nil, err
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(out.Data)))
	b := unsafe.Slice(out.Data, out.Size)
	ret := append([]byte(nil), b...)
	clear(b)
	return ret, nil
}

func saveSession(t sessionToken) error {
	path, err := deploymentTokenPath(t.NativeDeployment)
	if err != nil {
		return err
	}
	b, err := json.Marshal(t)
	if err != nil {
		return err
	}
	defer clear(b)
	enc, err := protect(b, true)
	if err != nil {
		return err
	}
	if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), "session-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(enc)
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(file.Name(), path)
}

func readSession() (sessionToken, error) { return readSessionFor("") }

func readSessionFor(key string) (sessionToken, error) {
	var t sessionToken
	path, err := deploymentTokenPath(key)
	if err != nil {
		return t, err
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return t, err
	}
	plain, err := protect(b, false)
	if err != nil {
		return t, err
	}
	defer clear(plain)
	err = json.Unmarshal(plain, &t)
	if err == nil && (t.Owner == "" || t.Access == "" || t.NativeDeployment != key ||
		(key != "" && (t.NativeSubject != t.Owner || t.NativeSession == "" || t.Refresh != "" || t.UseID || t.ID != "")) ||
		(key == "" && (t.NativeSubject != "" || t.NativeSession != "" || t.NativeSessionID != ""))) {
		err = errors.New("invalid session")
	}
	return t, err
}
