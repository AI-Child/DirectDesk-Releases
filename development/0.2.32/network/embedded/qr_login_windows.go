package main

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"

	"golang.org/x/oauth2"
	"rsc.io/qr"
)

const activationPage = "https://login.netbird.io/activate"

var deviceCodeFormat = regexp.MustCompile(`^[A-Z0-9]+(-[A-Z0-9]+)*$`)
var errScanExpired = errors.New("二维码已过期，请重新点击扫码登录。")
var errScanDenied = errors.New("这次扫码登录已被拒绝。")

type deviceProvider struct {
	config   oauth2.Config
	audience string
	useID    bool
}

func deviceGrantProvider(ctx context.Context) (deviceProvider, error) {
	client, err := cloudProviderClient(ctx)
	if err != nil {
		return deviceProvider{}, err
	}
	defer client.Close()
	flow, err := client.GetDeviceAuthorizationFlow()
	if err != nil {
		return deviceProvider{}, err
	}
	p := flow.GetProviderConfig()
	if p == nil || p.GetClientID() == "" || !officialLoginURL(p.GetDeviceAuthEndpoint()) || !officialLoginURL(p.GetTokenEndpoint()) {
		return deviceProvider{}, errOAuthProtocol
	}
	style := oauth2.AuthStyleInParams
	if p.GetClientSecret() != "" {
		style = oauth2.AuthStyleInHeader
	}
	return deviceProvider{config: oauth2.Config{ClientID: p.GetClientID(), ClientSecret: p.GetClientSecret(), Scopes: strings.Fields(p.GetScope()),
		Endpoint: oauth2.Endpoint{DeviceAuthURL: p.GetDeviceAuthEndpoint(), TokenURL: p.GetTokenEndpoint(), AuthStyle: style}},
		audience: p.GetAudience(), useID: p.GetUseIDToken()}, nil
}

func scanChallenge(p *oauth2.DeviceAuthResponse, now time.Time) (response, error) {
	if p == nil || !validCredential(p.DeviceCode) || p.DeviceCode == p.UserCode ||
		len(p.UserCode) < 4 || len(p.UserCode) > 20 || !deviceCodeFormat.MatchString(p.UserCode) ||
		p.VerificationURI != activationPage || p.VerificationURIComplete != activationPage+"?user_code="+p.UserCode ||
		p.Expiry.IsZero() || p.Expiry.After(now.Add(30*time.Minute)) || p.Interval < 0 || p.Interval > 120 {
		return response{}, errOAuthProtocol
	}
	if !p.Expiry.After(now) {
		return response{}, errScanExpired
	}
	code, err := qr.Encode(p.VerificationURIComplete, qr.M)
	if err != nil {
		return response{}, errOAuthProtocol
	}
	var modules strings.Builder
	for y := 0; y < code.Size; y++ {
		for x := 0; x < code.Size; x++ {
			if code.Black(x, y) {
				modules.WriteByte('1')
			} else {
				modules.WriteByte('0')
			}
		}
	}
	return response{Kind: "scanCode", Code: p.UserCode, Modules: modules.String()}, nil
}

func scanLogin(ctx context.Context, remember bool, emit func(response)) (sessionToken, error) {
	metadata, done := context.WithTimeout(ctx, tokenExchangeWindow)
	p, err := deviceGrantProvider(metadata)
	done()
	if err != nil {
		return sessionToken{}, safeOAuthError(err)
	}
	return scanWithProvider(context.WithValue(ctx, oauth2.HTTPClient, cloudHTTP), p, remember, emit)
}

func scanWithProvider(ctx context.Context, p deviceProvider, remember bool, emit func(response)) (sessionToken, error) {
	p.config.Scopes = loginScopes(p.config.Scopes, remember)
	var options []oauth2.AuthCodeOption
	if p.audience != "" {
		options = append(options, oauth2.SetAuthURLParam("audience", p.audience))
	}
	request, err := p.config.DeviceAuth(ctx, options...)
	if err != nil {
		return sessionToken{}, safeOAuthError(err)
	}
	challenge, err := scanChallenge(request, time.Now())
	if err != nil {
		return sessionToken{}, err
	}
	if ctx.Err() != nil {
		return sessionToken{}, errLoginCanceled
	}
	emit(challenge)
	token, err := p.config.DeviceAccessToken(ctx, request)
	if err != nil {
		var rejection *oauth2.RetrieveError
		if ctx.Err() != nil {
			return sessionToken{}, errLoginCanceled
		}
		if errors.Is(err, context.DeadlineExceeded) && !time.Now().Before(request.Expiry) {
			return sessionToken{}, errScanExpired
		}
		if errors.As(err, &rejection) {
			switch rejection.ErrorCode {
			case "access_denied":
				return sessionToken{}, errScanDenied
			case "expired_token":
				return sessionToken{}, errScanExpired
			}
		}
		return sessionToken{}, safeOAuthError(err)
	}
	t, err := updatedSession(sessionToken{UseID: p.useID, DeviceGrantClient: p.config.ClientID}, token)
	if err == nil {
		emit(response{Kind: "scanApproved"})
	}
	return t, err
}
