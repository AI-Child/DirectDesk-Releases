package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
)

const nativeTemplate = "desktop"

var (
	errNativeConfig           = errors.New("本机账号服务配置无效，请联系管理员。")
	errInvalidCredentials     = errors.New("账号或密码未通过验证，请重新输入。")
	errNativeExpired          = errors.New("账号会话已过期，请重新登录。")
	errNativeUnavailable      = errors.New("账号服务暂时无法连接，请稍后重试。")
	errNativeProtocol         = errors.New("无法核验账号服务的响应。")
	errNativeSecureConnection = errors.New("无法安全连接账号服务。")
)

type nativeDeployment struct {
	ManagementURL, IdentityURL string
	publishableKey             string
	http                       *http.Client
}

// Session is an issuer-provided native session token or rotating refresh
// token. Management independently verifies Access before exposing a device.
type nativeGrant struct {
	Access, Session, Subject, SessionID string
	Expires                             time.Time
}

func nativeBase(raw string, allowPath bool) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.Hostname() == "" || u.User != nil ||
		u.Opaque != "" || strings.ContainsAny(raw, "\\%?#") || strings.ContainsAny(u.Host, " \t\r\n") || strings.HasSuffix(u.Host, ":") {
		return nil, errNativeConfig
	}
	host := strings.ToLower(u.Hostname())
	// Reject ambiguous host spellings. Numeric loopback/test hosts are subject
	// to exactly the same TLS validation as ordinary deployment DNS names.
	for _, c := range host {
		if c < 33 || c > 126 {
			return nil, errNativeConfig
		}
	}
	if ip := net.ParseIP(host); ip != nil {
		host = ip.String()
	} else {
		for _, label := range strings.Split(host, ".") {
			if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
				return nil, errNativeConfig
			}
			for _, c := range label {
				if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-') {
					return nil, errNativeConfig
				}
			}
		}
	}
	port := u.Port()
	if port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != port {
			return nil, errNativeConfig
		}
	}
	u.Host = host
	if strings.Contains(host, ":") {
		u.Host = "[" + host + "]"
	}
	if port != "" && port != "443" {
		u.Host = net.JoinHostPort(host, port)
	}
	prefix := strings.TrimSuffix(u.Path, "/")
	if strings.Contains(u.Path, "//") || prefix != "" && (!allowPath || path.Clean(prefix) != prefix || !strings.HasPrefix(prefix, "/")) {
		return nil, errNativeConfig
	}
	for _, c := range prefix {
		if !(c == '/' || c == '_' || c == '-' || c == '.' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9') {
			return nil, errNativeConfig
		}
	}
	u.Path, u.RawPath = prefix, ""
	return u, nil
}

func newNativeDeployment(managementURL, identityURL string) (*nativeDeployment, error) {
	return configuredNativeDeployment(managementURL, identityURL, "")
}

func configuredNativeDeployment(managementURL, identityURL, publishableKey string) (*nativeDeployment, error) {
	m, err := nativeBase(managementURL, false)
	if err != nil {
		return nil, err
	}
	i, err := nativeBase(identityURL, true)
	if err != nil {
		return nil, errNativeConfig
	}
	// Paths on a shared origin must be disjoint from management REST and gRPC.
	if publishableKey != "" {
		if !validPublishableKey(publishableKey) || i.Path != "/auth/v1" {
			return nil, errNativeConfig
		}
	} else if i.Host == m.Host && i.Path != "/identity" {
		return nil, errNativeConfig
	}
	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment, TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout: 8 * time.Second, IdleConnTimeout: 30 * time.Second, ForceAttemptHTTP2: true,
	}
	return &nativeDeployment{ManagementURL: m.String(), IdentityURL: i.String(), publishableKey: publishableKey,
		http: &http.Client{Transport: transport, Timeout: 12 * time.Second}}, nil
}

func (d *nativeDeployment) key() string {
	provider := "kratos-v1"
	if d.publishableKey != "" {
		provider = "supabase-v1"
	}
	sum := sha256.Sum256([]byte(provider + "\x00" + d.ManagementURL + "\x00" + d.IdentityURL + "\x00" + nativeTemplate))
	return hex.EncodeToString(sum[:])
}

func nativeUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, b := range []byte(s) {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if b != '-' {
				return false
			}
		} else if !(b >= '0' && b <= '9' || b >= 'a' && b <= 'f') {
			return false
		}
	}
	return true
}

func nativeSecret(s string) bool {
	if s == "" || len(s) > 32768 {
		return false
	}
	for _, r := range s {
		if r < 0x21 || r > 0x7e {
			return false
		}
	}
	return true
}

// A gateway can return 401/403 without the issuer revoking the device. Never
// accept a failed exchange, but don't discard its saved grant on status alone.
func refreshRejection(body io.Reader) error {
	const limit = 16 << 10
	b, err := io.ReadAll(io.LimitReader(body, limit+1))
	var rejection struct {
		Code  string `json:"error_code"`
		OAuth string `json:"error"`
	}
	if err != nil || len(b) > limit || json.Unmarshal(b, &rejection) != nil {
		return errNativeUnavailable
	}
	switch rejection.Code {
	case "refresh_token_not_found", "refresh_token_already_used", "session_not_found", "session_expired", "user_banned", "user_not_found":
		return errNativeExpired
	case "":
		if rejection.OAuth == "invalid_grant" || rejection.OAuth == "access_denied" {
			return errNativeExpired
		}
	}
	return errNativeUnavailable
}

func (d *nativeDeployment) request(ctx context.Context, method, suffix, secret string, payload, result any, expected int) (int, error) {
	var content []byte
	if payload != nil {
		var err error
		content, err = json.Marshal(payload)
		if err != nil {
			return 0, errNativeProtocol
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, d.IdentityURL+suffix, bytes.NewReader(content))
	if err != nil {
		return 0, errNativeConfig
	}
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if d.publishableKey != "" {
		req.Header.Set("apikey", d.publishableKey)
		if secret != "" {
			req.Header.Set("Authorization", "Bearer "+secret)
		}
	} else if secret != "" {
		req.Header.Set("X-Session-Token", secret)
	}
	client := *d.http
	client.Jar = nil
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		var cert *tls.CertificateVerificationError
		if errors.As(err, &cert) {
			return 0, errNativeSecureConnection
		}
		var ne net.Error
		var op *net.OpError
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.As(err, &ne) && ne.Timeout() ||
			errors.As(err, &op) && (op.Op == "dial" || op.Op == "read" || op.Op == "write") {
			return 0, errNativeUnavailable
		}
		return 0, errNativeSecureConnection
	}
	defer resp.Body.Close()
	if resp.StatusCode != expected {
		if d.publishableKey != "" && suffix == "/token?grant_type=refresh_token" {
			switch resp.StatusCode {
			case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusUnprocessableEntity:
				return resp.StatusCode, refreshRejection(resp.Body)
			}
		}
		if resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 && resp.StatusCode <= 599 {
			return resp.StatusCode, errNativeUnavailable
		}
		return resp.StatusCode, errNativeProtocol
	}
	if result != nil {
		const limit = 512 << 10
		response, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
		if err != nil {
			return resp.StatusCode, errNativeUnavailable
		}
		if len(response) > limit || json.Unmarshal(response, result) != nil {
			return resp.StatusCode, errNativeProtocol
		}
	}
	return resp.StatusCode, nil
}

type kratosSession struct {
	ID       string `json:"id"`
	Active   bool   `json:"active"`
	Identity struct {
		ID string `json:"id"`
	} `json:"identity"`
	ExpiresAt time.Time `json:"expires_at"`
	Tokenized string    `json:"tokenized"`
}

func (d *nativeDeployment) Login(ctx context.Context, identifier, password string) (nativeGrant, error) {
	var empty nativeGrant
	if identifier == "" || len(identifier) > 512 || strings.TrimSpace(identifier) != identifier || strings.ContainsAny(identifier, "\r\n\x00") ||
		password == "" || len(password) > 4096 {
		return empty, errInvalidCredentials
	}
	if d.publishableKey != "" {
		return d.supabaseGrant(ctx, "password", map[string]string{"email": identifier, "password": password})
	}
	var flow struct {
		ID, Type string
		UI       struct {
			Method, Action string
			Nodes          []struct {
				Group      string
				Attributes struct {
					Name, Type string
					Disabled   bool
				}
			}
		}
	}
	_, err := d.request(ctx, http.MethodGet, "/self-service/login/api", "", nil, &flow, http.StatusOK)
	if err != nil {
		return empty, err
	}
	if !nativeUUID(flow.ID) || flow.Type != "api" || !strings.EqualFold(flow.UI.Method, http.MethodPost) {
		return empty, errNativeProtocol
	}
	hasPassword := false
	for _, node := range flow.UI.Nodes {
		if node.Group == "password" && node.Attributes.Name == "password" && node.Attributes.Type == "password" && !node.Attributes.Disabled {
			hasPassword = true
			break
		}
	}
	// Send the secret only to this exact route constructed from the installed
	// configuration, never to a destination supplied by a flow or a redirect.
	suffix := "/self-service/login?flow=" + flow.ID
	actionBase, ok := strings.CutSuffix(flow.UI.Action, "?flow="+flow.ID)
	actionURL, actionErr := nativeBase(actionBase, true)
	if !hasPassword || !ok || actionErr != nil || actionURL.String() != d.IdentityURL+"/self-service/login" {
		return empty, errNativeProtocol
	}
	var signed struct {
		SessionToken string        `json:"session_token"`
		Session      kratosSession `json:"session"`
	}
	body := struct {
		Method     string `json:"method"`
		Identifier string `json:"identifier"`
		Password   string `json:"password"`
	}{"password", identifier, password}
	status, err := d.request(ctx, http.MethodPost, suffix, "", body, &signed, http.StatusOK)
	if status == http.StatusBadRequest || status == http.StatusUnauthorized {
		return empty, errInvalidCredentials
	}
	if err != nil {
		return empty, err
	}
	if !nativeSecret(signed.SessionToken) {
		return empty, errNativeProtocol
	}
	grant, err := d.Refresh(ctx, signed.SessionToken)
	if err == nil && signed.Session.Active && signed.Session.Identity.ID == grant.Subject {
		return grant, nil
	}
	// No caller will own this newly issued session after a failed verification.
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	_ = d.Logout(cleanup, signed.SessionToken)
	if err != nil {
		return empty, err
	}
	return empty, errNativeProtocol
}

func (d *nativeDeployment) Refresh(ctx context.Context, session string) (nativeGrant, error) {
	var empty nativeGrant
	if !nativeSecret(session) {
		return empty, errNativeExpired
	}
	if d.publishableKey != "" {
		return d.supabaseGrant(ctx, "refresh_token", map[string]string{"refresh_token": session})
	}
	var info kratosSession
	status, err := d.request(ctx, http.MethodGet, "/sessions/whoami?tokenize_as="+nativeTemplate, session, nil, &info, http.StatusOK)
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return empty, errNativeExpired
	}
	if err != nil {
		return empty, err
	}
	if !info.Active || !info.ExpiresAt.After(time.Now()) {
		return empty, errNativeExpired
	}
	if !nativeUUID(info.Identity.ID) || !nativeSecret(info.Tokenized) {
		return empty, errNativeProtocol
	}
	c, err := d.nativeClaims(info.Tokenized, info.Identity.ID)
	if err != nil {
		return empty, err
	}
	expiry := time.Unix(c.Exp, 0)
	if info.ExpiresAt.Before(expiry) {
		expiry = info.ExpiresAt
	}
	return nativeGrant{Access: info.Tokenized, Session: session, Subject: c.Sub, Expires: expiry}, nil
}

type nativeAccessClaims struct {
	Sub, Iss, Role string
	Exp            int64
	SessionID      string `json:"session_id"`
}

// Binding and scheduling only; management independently verifies the JWT
// signature and audience, then returns the authenticated directory owner.
func (d *nativeDeployment) nativeClaims(token, subject string) (nativeAccessClaims, error) {
	var c nativeAccessClaims
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[2] == "" {
		return c, errNativeProtocol
	}
	var h struct{ Alg string }
	header, e1 := base64.RawURLEncoding.DecodeString(parts[0])
	claims, e2 := base64.RawURLEncoding.DecodeString(parts[1])
	sig, e3 := base64.RawURLEncoding.DecodeString(parts[2])
	if e1 != nil || e2 != nil || e3 != nil || len(sig) == 0 || json.Unmarshal(header, &h) != nil || h.Alg == "" || strings.EqualFold(h.Alg, "none") ||
		json.Unmarshal(claims, &c) != nil || !strings.HasPrefix(c.Iss, "https://") || strings.TrimSuffix(c.Iss, "/") != d.IdentityURL ||
		c.Sub != subject || !nativeUUID(c.Sub) || !time.Unix(c.Exp, 0).After(time.Now()) {
		return c, errNativeProtocol
	}
	if d.publishableKey != "" && (h.Alg != "ES256" && h.Alg != "RS256" || c.Role != "authenticated" || !nativeUUID(c.SessionID)) {
		return c, errNativeProtocol
	}
	return c, nil
}

func (d *nativeDeployment) Logout(ctx context.Context, session string) error {
	if !nativeSecret(session) {
		return errNativeExpired
	}
	if d.publishableKey != "" {
		status, err := d.request(ctx, http.MethodPost, "/logout?scope=local", session, nil, nil, http.StatusNoContent)
		if status == http.StatusUnauthorized || status == http.StatusForbidden {
			return errNativeExpired
		}
		return err
	}
	payload := struct {
		Session string `json:"session_token"`
	}{session}
	_, err := d.request(ctx, http.MethodDelete, "/self-service/logout/api", "", payload, nil, http.StatusNoContent)
	return err
}

func validPublishableKey(key string) bool {
	value, ok := strings.CutPrefix(key, "sb_publishable_")
	return ok && len(value) > 0 && len(key) <= 256 && strings.IndexFunc(value, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_')
	}) < 0
}

func (d *nativeDeployment) supabaseGrant(ctx context.Context, grant string, body map[string]string) (nativeGrant, error) {
	var result struct {
		Access    string              `json:"access_token"`
		Refresh   string              `json:"refresh_token"`
		TokenType string              `json:"token_type"`
		User      struct{ ID string } `json:"user"`
	}
	status, err := d.request(ctx, http.MethodPost, "/token?grant_type="+grant, "", body, &result, http.StatusOK)
	// A conflict during refresh can be another transaction rotating this device's
	// grant. The normal resume timer rereads its protected session before retrying.
	if grant == "refresh_token" && status == http.StatusConflict {
		return nativeGrant{}, errNativeUnavailable
	}
	if grant == "password" && (status == http.StatusBadRequest || status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusUnprocessableEntity) {
		return nativeGrant{}, errInvalidCredentials
	}
	if err != nil {
		return nativeGrant{}, err
	}
	if !strings.EqualFold(result.TokenType, "bearer") || !nativeSecret(result.Access) || !nativeSecret(result.Refresh) {
		return nativeGrant{}, errNativeProtocol
	}
	c, err := d.nativeClaims(result.Access, result.User.ID)
	if err != nil {
		return nativeGrant{}, err
	}
	return nativeGrant{Access: result.Access, Session: result.Refresh, Subject: c.Sub, SessionID: c.SessionID, Expires: time.Unix(c.Exp, 0)}, nil
}
